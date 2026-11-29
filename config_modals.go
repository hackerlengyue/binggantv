package main

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/choice"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
	"github.com/lobehub/lobe-mygo/pkg/field"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"kankan/internal/i18n"
	"kankan/internal/model"
	"kankan/internal/parser/m3u"
	"kankan/internal/source"
	"kankan/internal/store"
)

const proxyChoiceDirect = "__direct__"

// Smart link detection (Round 59, UI/UX P0-3): the Add Subscription form and Quick Play
// ask source.PlaylistSniffer what an ambiguous HTTP(S) address actually serves. An
// extensionless URL may be a subscription list, a single live stream, or an HTML login
// page; sniffing before importing/playing turns "0 channels" or a silent player failure
// into a clear, actionable answer.
//
// The probe state lives in package-level maps keyed by *app instead of new app fields so
// this flow stays inside the files that own it. Writers normally run on the UI thread;
// in a headless build an un-dispatched callback runs inline on the worker goroutine, so
// every access goes through the mutex.
type modalLinkProbe struct {
	checking bool
	kind     source.SniffOutcomeKind
	detail   string
	url      string
}

type appLinkProbes struct {
	mu       sync.Mutex
	add      modalLinkProbe
	quick    modalLinkProbe
	quickSeq uint64
}

// playlistSnifferCache is the bounded per-app Smart Add sniffer cache. Entries are keyed by
// transport policy (direct, a named/custom proxy URL, or the captured system-proxy policy),
// never by *http.Client pointer: a managed system-proxy client keeps the same pointer even
// when the OS/env proxy settings change, and an unbounded pointer-keyed map would retain
// every evicted client forever. A sniffer pins the client it was built with and caches probe
// outcomes by URL, so a policy change must get a new instance rather than replay the old
// route's classification.
type playlistSnifferCache struct {
	mu      sync.Mutex
	keys    []string
	entries map[string]*playlistSnifferEntry
}

// playlistSnifferEntry couples a cached policy sniffer with the release function
// of the transport pinned for it. A system-proxy sniffer owns a cloned client
// bound to one captured proxy snapshot, so evicting the policy (or shutting the
// app down) must close that clone's idle sockets.
type playlistSnifferEntry struct {
	sniffer    *source.PlaylistSniffer
	cleanup    func()
	cacheValid func(string) bool
}

// maxPlaylistSniffersPerApp bounds how many policy sniffers one app keeps alive.
const maxPlaylistSniffersPerApp = 16

var (
	appLinkProbesByApp    sync.Map // map[*app]*appLinkProbes
	playlistSnifferCaches sync.Map // map[*app]*playlistSnifferCache
)

// clearPlaylistSniffers drops every cached sniffer for this app (shutdown, or a policy reset).
func (a *app) clearPlaylistSniffers() {
	v, ok := playlistSnifferCaches.LoadAndDelete(a)
	if !ok {
		return
	}
	cache := v.(*playlistSnifferCache)
	cache.mu.Lock()
	cleanups := make([]func(), 0, len(cache.entries))
	for _, entry := range cache.entries {
		if entry != nil && entry.cleanup != nil {
			cleanups = append(cleanups, entry.cleanup)
		}
	}
	cache.entries = nil
	cache.keys = nil
	cache.mu.Unlock()
	for _, cleanup := range cleanups {
		cleanup()
	}
}

func (a *app) playlistSnifferCache() *playlistSnifferCache {
	if v, ok := playlistSnifferCaches.Load(a); ok {
		return v.(*playlistSnifferCache)
	}
	actual, _ := playlistSnifferCaches.LoadOrStore(a, &playlistSnifferCache{
		entries: make(map[string]*playlistSnifferEntry),
	})
	return actual.(*playlistSnifferCache)
}

// playlistSnifferForPolicyKey returns the sniffer cached for one transport policy key,
// evicting the oldest policy when the per-app bound is reached. The client is used
// only when the policy is stored for the first time.
func (a *app) playlistSnifferForPolicyKey(key string, client *http.Client) *source.PlaylistSniffer {
	return a.playlistSnifferForPolicyKeyValidated(key, "", nil, func() (*http.Client, func()) {
		return client, nil
	})
}

// playlistSnifferForPolicyKeyLazy is playlistSnifferForPolicyKey with deferred
// client construction: buildClient runs only when the policy is not cached yet.
func (a *app) playlistSnifferForPolicyKeyLazy(key string, buildClient func() (*http.Client, func())) *source.PlaylistSniffer {
	return a.playlistSnifferForPolicyKeyValidated(key, "", nil, buildClient)
}

// playlistSnifferForPolicyKeyValidated is playlistSnifferForPolicyKeyLazy with
// optional drift validation (used by system-proxy snapshots so a drifted native
// proxy never caches or replays another route's classification).
func (a *app) playlistSnifferForPolicyKeyValidated(key, probeURL string, cacheValid func(string) bool, buildClient func() (*http.Client, func())) *source.PlaylistSniffer {
	cache := a.playlistSnifferCache()
	var driftedCleanup func()
	cache.mu.Lock()
	if entry, ok := cache.entries[key]; ok {
		if entry.cacheValid == nil || probeURL == "" || entry.cacheValid(probeURL) {
			cache.mu.Unlock()
			return entry.sniffer
		}
		driftedCleanup = entry.cleanup
		delete(cache.entries, key)
		cache.keys = slices.DeleteFunc(cache.keys, func(k string) bool { return k == key })
	}
	cache.mu.Unlock()
	if driftedCleanup != nil {
		driftedCleanup()
	}

	client, cleanup := buildClient()
	if cleanup == nil {
		cleanup = func() {}
	}
	sniffer := source.NewPlaylistSniffer(client)
	if cacheValid != nil {
		sniffer.SetCacheValidator(cacheValid)
	}

	cache.mu.Lock()
	if cache.entries == nil {
		// The cache was cleared (shutdown or policy reset) while this client was
		// being built. Hand back the sniffer without retaining it.
		cache.mu.Unlock()
		cleanup()
		return sniffer
	}
	if entry, ok := cache.entries[key]; ok {
		if entry.cacheValid == nil || probeURL == "" || entry.cacheValid(probeURL) {
			// Another caller stored a valid policy while the client was being built.
			cache.mu.Unlock()
			cleanup()
			return entry.sniffer
		}
		if entry.cleanup != nil {
			driftedCleanup = entry.cleanup
		}
		delete(cache.entries, key)
		cache.keys = slices.DeleteFunc(cache.keys, func(k string) bool { return k == key })
	}
	var evicted []func()
	if driftedCleanup != nil {
		evicted = append(evicted, driftedCleanup)
	}
	if len(cache.entries) >= maxPlaylistSniffersPerApp {
		if len(cache.keys) == 0 {
			for _, entry := range cache.entries {
				if entry != nil && entry.cleanup != nil {
					evicted = append(evicted, entry.cleanup)
				}
			}
			clear(cache.entries)
		} else {
			oldest := cache.keys[0]
			cache.keys = cache.keys[1:]
			if entry := cache.entries[oldest]; entry != nil && entry.cleanup != nil {
				evicted = append(evicted, entry.cleanup)
			}
			delete(cache.entries, oldest)
		}
	}
	cache.entries[key] = &playlistSnifferEntry{sniffer: sniffer, cleanup: cleanup, cacheValid: cacheValid}
	cache.keys = append(cache.keys, key)
	cache.mu.Unlock()
	for _, fn := range evicted {
		fn()
	}
	return sniffer
}

// playlistSnifferPolicyRoute names the transport policy a probe through cfg will use
// and, for the live system proxy, returns the exact snapshot that must pin the
// probe's HTTP route. The snapshot is captured once here so the cache key and the
// request cannot resolve different OS/env proxy settings (P2 #8).
func (a *app) playlistSnifferPolicyRoute(cfg *model.Config, probeURL string) (string, *source.SystemProxySnapshot) {
	if cfg != nil {
		if cfg.DirectProxy() {
			return "direct", nil
		}
		if id := strings.TrimSpace(cfg.ProxyID); id != "" {
			if p, ok := a.userProxyByID(id); ok {
				return "proxy:" + strings.ToUpper(p.Type) + ":" + p.URLString(), nil
			}
			return "missing-proxy:" + id, nil
		}
	}
	pc := a.currentProxyConfig()
	switch {
	case pc.UseCustomProxy:
		return "proxy:" + strings.ToUpper(pc.CustomProxyType) + ":" + strings.TrimSpace(pc.CustomProxyAddr), nil
	case pc.UseSystemProxy:
		if !source.HasSystemProxyEnv() {
			// Native OS/PAC resolution can block on PAC evaluation and drift
			// between hops; avoid calling CaptureSystemProxySnapshot on the UI
			// thread or caching across probes under a shared snapshot.
			return "sys:native", nil
		}
		snap := source.CaptureSystemProxySnapshot()
		return "sys:" + snap.TransportKey(strings.TrimSpace(probeURL)), snap
	default:
		return "direct", nil
	}
}

// playlistSnifferPolicyKey names the transport policy a probe through cfg will use. Two
// probes share a sniffer only when they share the effective route: the system-proxy
// snapshot's transport key changes with the OS/env policy, so a moved proxy invalidates
// the cached classification instead of replaying it.
func (a *app) playlistSnifferPolicyKey(cfg *model.Config, probeURL string) string {
	key, _ := a.playlistSnifferPolicyRoute(cfg, probeURL)
	return key
}

// playlistSnifferForRequest returns the sniffer a probe through cfg uses. For the
// system-proxy policy it clones baseClient against the same snapshot that produced
// the cache key, so a proxy change between key creation and the HTTP request cannot
// store one route's classification under another route's cache key. The clone is
// released with its policy entry on eviction/shutdown.
func (a *app) playlistSnifferForRequest(cfg *model.Config, probeURL string, baseClient *http.Client) *source.PlaylistSniffer {
	key, snap := a.playlistSnifferPolicyRoute(cfg, probeURL)
	if key == "sys:native" {
		// In native OS/PAC mode, probe with the live baseClient on the worker
		// goroutine without blocking the UI thread on PAC or caching results
		// across OS proxy changes.
		if baseClient == nil {
			baseClient = source.DefaultHTTPClient(0)
		}
		sniffer := source.NewPlaylistSniffer(baseClient)
		sniffer.SetCacheValidator(func(string) bool { return false })
		return sniffer
	}
	if snap == nil {
		return a.playlistSnifferForPolicyKey(key, baseClient)
	}
	return a.playlistSnifferForPolicyKeyValidated(key, strings.TrimSpace(probeURL), snap.CacheValid, func() (*http.Client, func()) {
		if baseClient == nil {
			baseClient = source.DefaultHTTPClient(0)
		}
		return source.CloneClientWithProxy(baseClient, snap.ProxyFunc())
	})
}

// playlistSnifferForChannelRequest returns the policy-pinned sniffer for a
// standalone channel probe such as Quick Play, honoring per-channel HTTP/SOCKS5
// proxy fields before falling back to the global proxy policy.
func (a *app) playlistSnifferForChannelRequest(ch model.Channel, probeURL string, baseClient *http.Client) *source.PlaylistSniffer {
	if proxyURL, err := a.resolveProxyURLForChannel(nil, ch); err == nil && proxyURL != "" {
		return a.playlistSnifferForPolicyKey("proxy:ch:"+proxyURL, baseClient)
	}
	if a.disableSystemProxyForChannel(nil, ch) {
		return a.playlistSnifferForPolicyKey("direct", baseClient)
	}
	return a.playlistSnifferForRequest(nil, probeURL, baseClient)
}

// duplicateConfigPrompt is the pending "this config already exists" confirmation of the
// Add Config forms (APTV Ch. 14.1 duplicateConfig: parseError / xtreamDetected /
// blankConfigTip / duplicateConfig / saveError). It lives in a package-level map keyed by
// *app for the same reason as the link probes: the flow stays inside the files that own it.
type duplicateConfigPrompt struct {
	mu          sync.Mutex
	open        bool
	kind        string // "remote" / "xtream" / "stalker"
	fingerprint string
	title       string
	approved    string // "<kind>\x00<fingerprint>" the user allowed, consumed by the next submit
}

var duplicateConfigPrompts sync.Map // map[*app]*duplicateConfigPrompt

func (a *app) duplicateConfigPromptForApp() *duplicateConfigPrompt {
	if v, ok := duplicateConfigPrompts.Load(a); ok {
		return v.(*duplicateConfigPrompt)
	}
	actual, _ := duplicateConfigPrompts.LoadOrStore(a, &duplicateConfigPrompt{})
	return actual.(*duplicateConfigPrompt)
}

// consumeDuplicateConfigApproval reports whether the user already chose 仍然添加 for this
// exact config, clearing the approval so it authorizes one save only.
func (a *app) consumeDuplicateConfigApproval(kind, fingerprint string) bool {
	p := a.duplicateConfigPromptForApp()
	p.mu.Lock()
	defer p.mu.Unlock()
	want := kind + "\x00" + fingerprint
	if p.approved == want {
		p.approved = ""
		return true
	}
	return false
}

// promptDuplicateConfig arms the confirmation dialog and stops the form's busy state so
// the user can answer it.
func (a *app) promptDuplicateConfig(kind, fingerprint, title string) {
	p := a.duplicateConfigPromptForApp()
	p.mu.Lock()
	p.open = true
	p.kind = kind
	p.fingerprint = fingerprint
	p.title = title
	p.mu.Unlock()
	a.addModalBusy = false
}

func (a *app) duplicateConfigPromptOpen() bool {
	p := a.duplicateConfigPromptForApp()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.open
}

// configRemoteURLKey normalizes a config endpoint for duplicate comparison: scheme and
// host are case-insensitive, a trailing slash is ignored, and path/query stay significant.
func configRemoteURLKey(raw string) string {
	trimmed := strings.TrimSpace(raw)
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return strings.ToLower(strings.TrimRight(trimmed, "/"))
	}
	key := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + strings.TrimRight(u.EscapedPath(), "/")
	if u.RawQuery != "" {
		key += "?" + u.RawQuery
	}
	return key
}

// normalizeStalkerMAC compares MAC addresses in their common colon-uppercase spelling.
func normalizeStalkerMAC(mac string) string {
	return strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(mac), "-", ":"))
}

// findDuplicateConfig reports an existing non-archived config that the pending add would
// duplicate: the same remote URL, the same Xtream host + username, or the same Stalker
// portal + MAC (APTV Ch. 14.1 duplicateConfig).
func (a *app) findDuplicateConfig(kind, urlKey, username, mac string) *model.Config {
	for _, cfg := range a.configs {
		if cfg == nil || cfg.Archive || configRemoteURLKey(cfg.RemoteURL) != urlKey {
			continue
		}
		switch kind {
		case "remote":
			if cfg.Type == model.ConfigTypeRemote {
				return cfg
			}
		case "xtream":
			if cfg.Type == model.ConfigTypeXtream && strings.EqualFold(strings.TrimSpace(cfg.Username), strings.TrimSpace(username)) {
				return cfg
			}
		case "stalker":
			if cfg.Type == model.ConfigTypeStalker && normalizeStalkerMAC(cfg.Password) == normalizeStalkerMAC(mac) {
				return cfg
			}
		}
	}
	return nil
}

// renderDuplicateConfigAlert shows the duplicateConfig confirmation above the Add Config
// form. 取消 is the Enter default, so a stray Enter never creates the duplicate.
func (a *app) renderDuplicateConfigAlert(c *ui.Context) {
	p := a.duplicateConfigPromptForApp()
	p.mu.Lock()
	if !p.open {
		p.mu.Unlock()
		return
	}
	kind, fingerprint, title := p.kind, p.fingerprint, p.title
	p.mu.Unlock()
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	open := true
	switch settingsAlertDialog(c, "alert-dup-config", &open,
		tr("已存在相同的配置"),
		fmt.Sprintf(tr("配置「%s」已存在，仍然添加会创建一条重复的配置。确定继续吗？"), title),
		tr("仍然添加"), tr("取消")) {
	case 0:
		p.mu.Lock()
		p.open = false
		p.approved = kind + "\x00" + fingerprint
		p.mu.Unlock()
		switch kind {
		case "remote":
			a.submitRemoteConfig()
		case "xtream":
			a.submitXtreamConfig()
		case "stalker":
			a.submitStalkerConfig()
		}
	case 1, ui.AlertDismissed:
		p.mu.Lock()
		p.open = false
		p.mu.Unlock()
	}
}

func (a *app) linkProbes() *appLinkProbes {
	if v, ok := appLinkProbesByApp.Load(a); ok {
		return v.(*appLinkProbes)
	}
	actual, _ := appLinkProbesByApp.LoadOrStore(a, &appLinkProbes{})
	return actual.(*appLinkProbes)
}

func (a *app) setAddLinkProbe(probe modalLinkProbe) {
	p := a.linkProbes()
	p.mu.Lock()
	p.add = probe
	p.mu.Unlock()
}

func (a *app) setQuickLinkProbe(probe modalLinkProbe) {
	p := a.linkProbes()
	p.mu.Lock()
	p.quick = probe
	p.mu.Unlock()
}

// addLinkProbeView returns the Add Subscription probe, dropping it as soon as the URL it
// belongs to is no longer the field's value.
func (a *app) addLinkProbeView() modalLinkProbe {
	p := a.linkProbes()
	p.mu.Lock()
	probe := p.add
	if probe.url != "" && probe.url != strings.TrimSpace(a.formURL) {
		p.add = modalLinkProbe{}
		probe = modalLinkProbe{}
	}
	p.mu.Unlock()
	return probe
}

// quickLinkProbeView is addLinkProbeView for the Quick Play window.
func (a *app) quickLinkProbeView() modalLinkProbe {
	p := a.linkProbes()
	p.mu.Lock()
	probe := p.quick
	if probe.url != "" && probe.url != strings.TrimSpace(a.quickPlayURL) {
		p.quick = modalLinkProbe{}
		probe = modalLinkProbe{}
	}
	p.mu.Unlock()
	return probe
}

// quickLinkProbeSnapshot returns the raw Quick Play probe without the URL staleness check.
func (a *app) quickLinkProbeSnapshot() modalLinkProbe {
	p := a.linkProbes()
	p.mu.Lock()
	probe := p.quick
	p.mu.Unlock()
	return probe
}

// playlistSniffer returns the sniffer bound to the app-wide proxy policy. It must be called
// on the UI thread: building it resolves the app's proxy-aware HTTP client (effectiveHTTPClient
// updates the pooled managed client), and sniffing itself may then run on a worker.
func (a *app) playlistSniffer() *source.PlaylistSniffer {
	var client *http.Client
	if c, err := a.effectiveHTTPClient(); err == nil {
		client = c
	}
	probe := strings.TrimSpace(a.quickPlayURL)
	return a.playlistSnifferForRequest(nil, probe, client)
}

// playlistSnifferForClient keeps the Round 59 per-*http.Client isolation contract for direct
// callers (notably tests), but stores the instance in the same bounded per-app cache so no
// client pointer can be retained without limit. Production call sites key by transport policy
// through playlistSnifferForPolicyKey instead.
func (a *app) playlistSnifferForClient(client *http.Client) *source.PlaylistSniffer {
	return a.playlistSnifferForPolicyKey(fmt.Sprintf("client:%p", client), client)
}

// isExtensionlessHTTPURL reports whether raw is an HTTP(S) URL whose path carries no file
// extension, so its kind cannot be told from the address alone and must be sniffed.
func isExtensionlessHTTPURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return false
	}
	return path.Ext(u.Path) == ""
}

// isSubscriptionListURL reports whether raw's path extension names a list format that is
// never a single live stream (.m3u / .txt). .m3u8 is deliberately excluded: an HLS media
// playlist is a perfectly normal single channel.
func isSubscriptionListURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return false
	}
	switch strings.ToLower(path.Ext(u.Path)) {
	case ".m3u", ".txt":
		return true
	}
	return false
}

// smartAddDispatchScope covers every surface the config form can be rendered on: the
// fallback modal inside the main window and the dedicated Add/Edit Config window, which
// the window manager groups under winScopeSettings.
const smartAddDispatchScope = winScopeMain | winScopeSettings

// applyRemoteLinkOutcome reports a sniffer classification on the Add Subscription form.
// It runs on the UI thread; the caller has already checked the modal generation.
func (a *app) applyRemoteLinkOutcome(rawURL string, out source.SniffOutcome, failurePrefix string) {
	if strings.TrimSpace(a.formURL) != strings.TrimSpace(rawURL) {
		a.setAddLinkProbe(modalLinkProbe{})
		return
	}
	a.addModalBusy = false
	switch out.Kind {
	case source.SniffOutcomeSingleStream:
		a.formError = ""
		a.setAddLinkProbe(modalLinkProbe{kind: out.Kind, detail: out.Detail, url: rawURL})
	case source.SniffOutcomeRejected:
		a.setAddLinkProbe(modalLinkProbe{})
		a.formError = failurePrefix + out.Detail
	default:
		a.setAddLinkProbe(modalLinkProbe{kind: out.Kind, detail: out.Detail, url: rawURL})
	}
}

// applySniffedLinkOutcome folds an optional fallback sniff into a failed or empty remote
// import: a single stream and an HTML/JSON rejection replace the cryptic parse error with
// what the address really serves. It returns true when it took over the outcome.
//
// A rejection without an HTTP status means the sniff itself could not reach the server
// (timeout, DNS, proxy mismatch), which says nothing about the content: the original
// fetch error stays in that case.
func (a *app) applySniffedLinkOutcome(rawURL string, out source.SniffOutcome, failurePrefix string) bool {
	if out.Kind == source.SniffOutcomeRejected && out.StatusCode == 0 {
		return false
	}
	if out.Kind != source.SniffOutcomeSingleStream && out.Kind != source.SniffOutcomeRejected {
		return false
	}
	if strings.TrimSpace(a.formURL) != strings.TrimSpace(rawURL) {
		return true
	}
	if out.Kind == source.SniffOutcomeSingleStream {
		a.formError = ""
		a.setAddLinkProbe(modalLinkProbe{kind: out.Kind, detail: out.Detail, url: rawURL})
		return true
	}
	a.setAddLinkProbe(modalLinkProbe{})
	a.formError = failurePrefix + out.Detail
	return true
}

// smartSingleStreamChannel builds the one-channel payload the "play now" / "save as
// single-channel config" actions use from the current Add Subscription form fields.
func (a *app) smartSingleStreamChannel() (model.Channel, bool) {
	raw := strings.TrimSpace(a.formURL)
	if !m3u.IsSupportedStreamURL(raw) {
		return nil, false
	}
	name := strings.TrimSpace(a.formTitle)
	if name == "" {
		name = source.DetectURL(raw).Title
	}
	if name == "" {
		name = i18n.T(a.settings.language, "快速播放")
	}
	ch := model.Channel{
		model.KeyName:       name,
		model.KeyURL:        raw,
		model.KeyGroupTitle: i18n.T(a.settings.language, "快速播放"),
	}
	setOpt := func(k, v string) {
		if v = strings.TrimSpace(v); v != "" {
			ch[k] = v
		}
	}
	setOpt(model.KeyHTTPUserAgent, a.formUA)
	setOpt(model.KeyHTTPReferrer, a.formReferer)
	setOpt(model.KeyHTTPHeader, a.formHeaders)
	ch.EnsureKey()
	return ch, true
}

// playSmartSingleStream plays the sniffed direct stream without saving a subscription.
func (a *app) playSmartSingleStream() {
	ch, ok := a.smartSingleStreamChannel()
	if !ok {
		a.formError = i18n.T(a.settings.language, "请输入有效的直播流地址（请检查协议和端口）")
		return
	}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
}

// saveSmartSingleStreamConfig stores the sniffed direct stream as a one-channel blank
// config, mirroring the "存为空白配置" conversion but with the clearer single-stream name.
func (a *app) saveSmartSingleStreamConfig() {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	ch, ok := a.smartSingleStreamChannel()
	if !ok {
		a.formError = tr("请输入有效的直播流地址（请检查协议和端口）")
		return
	}
	cfg := source.NewBlankConfig(ch.Name(), &ch)
	a.applyFormOptionsToConfig(cfg, true)
	if err := a.saveAndActivateConfig(cfg, false); err != nil {
		a.formError = tr("保存失败：") + err.Error()
		return
	}
	a.setAddLinkProbe(modalLinkProbe{})
	a.closeAddConfigModal()
	a.setNotice(tr("已添加单频道配置「")+cfg.DisplayTitle()+"」", false)
}

// detectRemoteLinkAsync runs the smart-detect action: classify the typed address without
// importing it, so the user learns what it is before saving.
func (a *app) detectRemoteLinkAsync() {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	raw := strings.TrimSpace(a.formURL)
	if !m3u.IsValidHTTPURL(raw) {
		a.formError = tr("请输入有效的 http:// 或 https:// 订阅地址")
		return
	}
	// Resolve every localized string, the request headers and the configuration-specific
	// HTTP client on the UI thread: the callback below may run inline on the worker when no
	// dispatcher is wired. The sniffer must probe through the draft's resolved proxy policy
	// (or its direct route), never through a client pinned by an earlier, unrelated config.
	failurePrefix := tr("链接检测失败：")
	draft := &model.Config{Type: model.ConfigTypeRemote, RemoteURL: raw}
	a.applyFormOptionsToConfig(draft, true)
	sniffHeaders := a.withEffectiveRequestHeaders(draft).Headers
	client, clientErr := a.httpClientForConfig(draft)
	if clientErr != nil {
		a.formError = clientErr.Error()
		return
	}
	sniffer := a.playlistSnifferForRequest(draft, raw, client)
	ctx := a.baseContext()
	myGen := a.addModalGen

	a.formError = ""
	a.addModalBusy = false
	a.setAddLinkProbe(modalLinkProbe{checking: true, url: raw})
	go func() {
		out := sniffer.Sniff(ctx, raw, sniffHeaders, "")
		a.dispatchTo(smartAddDispatchScope, func() {
			if a.addModalGen != myGen || !a.addModalOpen {
				return
			}
			a.applyRemoteLinkOutcome(raw, out, failurePrefix)
		})
	}()
}

// configFormStackWidth is the window width below which a config form's two-column rows
// stack into one column: at the 520x460 config-form window a side-by-side server
// credential pair (or a field and its switches) squeezes past the modal's right edge.
const configFormStackWidth float32 = 580

// configFormColumns lays a config form's main fields and its display-switch panel side by
// side when the window has room, and stacks them in one column when it is narrow.
func configFormColumns(c *ui.Context, winW float32, left, right func()) {
	if winW > 0 && winW < configFormStackWidth {
		ui.Column(c).FillWidth().Gap(12).Children(func() {
			ui.Column(c).FillWidth().MinWidth(0).Gap(10).Children(left)
			ui.Column(c).FillWidth().Children(right)
		})
		return
	}
	ui.Row(c).FillWidth().Gap(14).AlignItems(ui.Start).Children(func() {
		ui.Column(c).Grow(3).MinWidth(0).Gap(10).Children(left)
		ui.Column(c).Grow(2).MinWidth(200).Children(right)
	})
}

// configFormFieldRow lays two fields of a config form in one row when the window has
// room, and one under the other when it is narrow, so neither input is clipped.
func configFormFieldRow(c *ui.Context, winW float32, left, right func()) {
	if winW > 0 && winW < configFormStackWidth {
		ui.Column(c).FillWidth().Gap(10).Children(func() {
			ui.Column(c).FillWidth().Children(left)
			ui.Column(c).FillWidth().Children(right)
		})
		return
	}
	ui.Row(c).FillWidth().Gap(10).Children(func() {
		ui.Column(c).Grow(1).MinWidth(0).Children(left)
		ui.Column(c).Grow(1).MinWidth(0).Children(right)
	})
}

// modalClampedWidth fits a modal's desired content width inside the window, keeping a
// 24 DIP margin on each side, so a 720x480 window never clips the modal's right edge.
func modalClampedWidth(c *ui.Context, desired float32) float32 {
	winW, _ := c.Size()
	if winW <= 0 {
		return desired
	}
	return min(desired, max(float32(320), winW-48))
}

// clearOnChange clears *err as soon as in's bound value changes, so a validation message
// never outlives the value it complained about.
func clearOnChange(in ui.Element, err *string) ui.Element {
	if err != nil && *err != "" && in.Changed() {
		*err = ""
	}
	return in
}

// fusionURLFieldBad reports whether raw is the fusion address the last submit error
// complained about. Addresses that do parse are never marked, so the red border follows
// the actual failure instead of sitting on the optional channel name.
func (a *app) fusionURLFieldBad(raw string) bool {
	return a.channelFormError != "" && !m3u.IsSupportedStreamURL(strings.TrimSpace(raw))
}

// fusionURLFieldError returns the helper text for the fusion video (audio=false) or audio
// field. The error attaches to the address that failed; when neither address looks invalid
// (e.g. the target config disappeared) it stays on the video field.
func (a *app) fusionURLFieldError(audio bool) string {
	if a.channelFormError == "" {
		return ""
	}
	vidBad := a.fusionURLFieldBad(a.chFusionVideoURL)
	audBad := a.fusionURLFieldBad(a.chFusionAudioURL)
	if audio {
		if audBad && !vidBad {
			return a.channelFormError
		}
		return ""
	}
	if vidBad || !audBad {
		return a.channelFormError
	}
	return ""
}

// submitConfigForm runs the active Add / Edit Config form's submit action (Cmd/Ctrl+Enter
// and the form host's shortcut). Each tab keeps its own validation and busy handling.
func (a *app) submitConfigForm() {
	switch {
	case a.addModalOpen:
		if a.addModalBusy {
			return
		}
		switch a.addTabIndex {
		case 0:
			a.submitRemoteConfig()
		case 1:
			a.submitLocalPasteConfig()
		case 2:
			a.submitBlankConfig()
		case 3:
			a.submitMergeConfigAsync()
		case 4:
			a.submitXtreamConfig()
		case 5:
			a.submitStalkerConfig()
		}
	case a.editCfgModalOpen:
		a.saveEditedConfigWithRefresh(false)
	}
}

// submitChannelModalForm runs the active Add Channel tab's submit action (Cmd/Ctrl+Enter).
// The "from favorites" tab adds on the row button, so Enter does nothing there.
func (a *app) submitChannelModalForm() {
	if !a.channelModalOpen || a.channelModalBusy {
		return
	}
	switch a.channelModalTab {
	case 0:
		a.submitSingleChannel()
	case 1:
		a.submitBatchChannelsAsync()
	case 2:
		a.submitFusionChannel()
	}
}

func addConfigFormTitle(language string, tab int) string {
	titles := []string{
		i18n.T(language, "添加订阅配置"),
		i18n.T(language, "粘贴导入本地配置"),
		i18n.T(language, "添加空白配置"),
		i18n.T(language, "添加聚合配置"),
		i18n.T(language, "添加 Xtream Codes"),
		i18n.T(language, "添加 Stalker Portal"),
	}
	if tab >= 0 && tab < len(titles) {
		return titles[tab]
	}
	return titles[0]
}

func (a *app) openAddConfigModal(tab int) {
	a.addModalGen++
	a.addModalOpen = true
	a.editCfgModalOpen = false
	a.clearEditConfigOrigin()
	a.addModalBusy = false
	a.addTabIndex = tab
	a.formTitle = ""
	a.formURL = ""
	a.formUA = ""
	a.formReferer = ""
	a.formHeaders = ""
	a.formEPGURL = ""
	a.formPasteText = ""
	a.formUsername = ""
	a.formPassword = ""
	a.formMAC = ""
	a.formAutoRefresh = true
	a.formRefreshMins = model.DefaultRefreshIntervalMinutes
	a.formNoPreview = tab == 5
	a.formAutoRefreshPreview = false
	a.formHideDelay = false
	a.formHideBuiltinLogo = false
	a.formHideGroup = false
	// APTV Ch. 6.2: applying the form's UA/Referer/headers to the subscription fetch
	// itself is opt-in, so a new config never sends player headers to the list API.
	a.formFetchWithHeaders = false
	a.formProxyChoice = ""
	// APTV Ch. 6.4.1: the add-config 高级设置 disclosure is a persisted preference, not reset
	// on every open.
	a.formAdvancedOpen = a.settings.addConfigAdvancedExpanded
	a.mergeSelectedIDs = nil
	a.mergeSearchQuery = ""
	a.formError = ""
	a.setAddLinkProbe(modalLinkProbe{})
	if a.hasConfigFormWindow() {
		a.openConfigFormWindow(addConfigFormTitle(a.settings.language, tab))
	}
}

func (a *app) closeAddConfigModal() {
	a.addModalOpen = false
	a.addModalBusy = false
	a.addModalGen++
	a.setAddLinkProbe(modalLinkProbe{})
	p := a.duplicateConfigPromptForApp()
	p.mu.Lock()
	p.open, p.approved = false, ""
	p.mu.Unlock()
	if !a.editCfgModalOpen {
		a.closeConfigFormWindow()
	}
}

func (a *app) closeEditConfigModal() {
	a.editCfgModalOpen = false
	a.clearEditConfigOrigin()
	if !a.addModalOpen {
		a.closeConfigFormWindow()
	}
}

func splitStandardHeaders(h map[string]string) (ua, ref, rest string) {
	if len(h) == 0 {
		return "", "", ""
	}
	other := make(map[string]string, len(h))
	for k, v := range h {
		switch {
		case strings.EqualFold(k, "User-Agent"):
			ua = v
		case strings.EqualFold(k, "Referer"):
			ref = v
		default:
			other[k] = v
		}
	}
	return ua, ref, formatHeadersString(other)
}

func combineStandardHeaders(ua, ref, rawRest string) map[string]string {
	hdrs := source.ParseCustomHeaders(rawRest)
	setCI := func(k, v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		if hdrs == nil {
			hdrs = make(map[string]string)
		}
		for existing := range hdrs {
			if strings.EqualFold(existing, k) {
				delete(hdrs, existing)
				break
			}
		}
		hdrs[k] = v
	}
	setCI("User-Agent", ua)
	setCI("Referer", ref)
	if len(hdrs) == 0 {
		return nil
	}
	return hdrs
}

func (a *app) openEditConfigModal(cfg *model.Config) {
	if cfg == nil {
		return
	}
	// Capture the metadata the form loads before any field is edited: the save below may only
	// overwrite a column that still holds this value (or the value it writes), so a restore
	// that changed the title while the form was open is reported instead of reverted.
	a.setEditConfigOrigin(cfg)
	a.editCfgModalOpen = true
	a.editCfgID = cfg.ID
	a.editCfgType = cfg.Type
	a.editCfgTitle = cfg.DisplayTitle()
	a.editCfgURL = cfg.RemoteURL
	ua, ref, rest := splitStandardHeaders(cfg.Headers)
	a.editCfgUA = ua
	a.editCfgReferer = ref
	a.editCfgHeaders = rest
	a.editCfgUsername = cfg.Username
	a.editCfgPassword = cfg.Password
	a.editCfgEPGURL = cfg.EPGURL
	if cfg.DirectProxy() {
		a.editCfgProxyID = proxyChoiceDirect
	} else {
		// Normalise once on open, never in the render pass: a named proxy deleted in
		// Settings while the form was closed falls back to the global proxy here.
		a.editCfgProxyID = a.resolveNamedProxyChoice(cfg.ProxyID)
	}
	mins := cfg.RefreshInterval
	if mins <= 0 {
		mins = model.DefaultRefreshIntervalMinutes
	}
	a.editCfgRefreshMins = float64(mins)
	a.editCfgAutoRefresh = cfg.AutoRefresh
	a.editCfgAutoRefreshPreview = cfg.AutoRefreshPreview
	a.editCfgNoPreview = cfg.NoPreview
	a.editCfgHideDelay = cfg.HideDelay
	a.editCfgHideBuiltinLogo = cfg.HideBuiltinLogo()
	a.editCfgHideGroup = cfg.HideGroup()
	a.editCfgFetchWithHeaders = cfg.FetchWithHeaders()
	a.editCfgAdvancedOpen = ua != "" || ref != "" || rest != "" || a.editCfgProxyID != "" || cfg.EPGURL != ""
	a.editCfgMergeSelectedIDs = slices.Clone(cfg.MergeSourceIDs)
	a.mergeSearchQuery = ""
	a.addModalOpen = false
	a.editCfgError = ""
	if a.hasConfigFormWindow() {
		a.openConfigFormWindow(i18n.T(a.settings.language, "修改配置"))
	}
}

func formatHeadersString(h map[string]string) string {
	if len(h) == 0 {
		return ""
	}
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+": "+h[k])
	}
	return strings.Join(parts, "\n")
}

// buildProxySelectOptions builds ID-keyed SelectOptions for proxy pickers, disambiguating
// duplicate display names with their host:port so every named proxy remains uniquely selectable.
func (a *app) buildProxySelectOptions() []field.SelectOption {
	nameCount := make(map[string]int, len(a.userProxies))
	for _, p := range a.userProxies {
		nameCount[p.DisplayName()]++
	}
	opts := make([]field.SelectOption, 0, len(a.userProxies)+2)
	opts = append(opts,
		field.SelectOption{Value: "", Label: i18n.T(a.settings.language, "跟随全局代理")},
		field.SelectOption{Value: proxyChoiceDirect, Label: i18n.T(a.settings.language, "直连（不使用代理）")},
	)
	for _, p := range a.userProxies {
		lbl := p.DisplayName()
		if nameCount[lbl] > 1 {
			lbl = fmt.Sprintf("%s (%s:%s)", lbl, p.Host, p.Port)
		}
		opts = append(opts, field.SelectOption{Value: p.ID, Label: lbl})
	}
	return opts
}

func (a *app) openAddChannelModal(cfgID string) {
	a.openAddChannelModalTab(cfgID, 0)
}

func (a *app) openAddChannelModalTab(cfgID string, tab int) {
	a.channelModalGen++
	a.channelModalOpen = true
	a.channelModalBusy = false
	a.channelModalCfgID = cfgID
	a.channelModalTab = tab
	a.chFormURL = ""
	a.chFormName = ""
	a.chFormGroup = ""
	a.chFormTvgID = ""
	a.chFormTvgName = ""
	a.chFormLogo = ""
	a.chFormUA = ""
	a.chFormReferer = ""
	a.chFormHeaders = ""
	a.chFormCatchup = ""
	a.chFormCatchupSource = ""
	a.chFormHTTPProxy = ""
	a.chFormSOCKS5Proxy = ""
	a.chFormBatchText = ""
	a.chFusionVideoURL = ""
	a.chFusionAudioURL = ""
	a.chFusionVideoDelay = 0
	a.chFusionAudioDelay = 0
	a.channelFormError = ""
}

func (a *app) closeAddChannelModal() {
	a.channelModalOpen = false
	a.channelModalBusy = false
	a.channelModalGen++
}

func (a *app) syncLANPendingHead() {
	for len(a.lanPendingQueue) > 0 && a.lanPendingQueue[0].session != a.lanSessionID {
		a.lanPendingQueue = a.lanPendingQueue[1:]
	}
	if len(a.lanPendingQueue) == 0 {
		a.lanPendingSession = 0
		a.lanPendingPrepared = nil
		a.lanPendingTitle = ""
		a.lanPendingCount = 0
		return
	}
	head := a.lanPendingQueue[0]
	a.lanPendingSession = head.session
	a.lanPendingPrepared = head.prepared
	a.lanPendingTitle = head.title
	a.lanPendingCount = head.count
}

func (a *app) openLANUploadModal() {
	lang := a.settings.language
	a.lanModalOpen = true
	a.lanError = ""
	a.lanStatus = i18n.T(lang, "等待局域网浏览器使用下方带访问令牌的地址上传...")
	if a.lanServer != nil {
		a.lanURL = a.lanServer.URL()
		return
	}
	a.lanSessionID++
	mySession := a.lanSessionID
	a.lanPendingQueue = nil
	a.syncLANPendingHead()

	srv, err := source.StartLANUploadServer("", func(title string, raw []byte) error {
		cfg, parseErr := source.ImportLocalBytes(title, raw)
		if parseErr != nil {
			return parseErr
		}
		cfg.ID = store.NewID("cfg")
		cfg.Selected = false
		prepared, prepErr := store.PrepareConfigSaveNormalized(cfg)
		if prepErr != nil {
			return prepErr
		}

		// Queue in FIFO order for explicit desktop confirmation so sequential uploads never overwrite each other.
		const maxPendingLANUploads = 16
		var checkErr error
		a.dispatchSync(func() {
			if a.lanSessionID != mySession || !a.lanModalOpen {
				checkErr = errors.New(i18n.T(lang, "上传窗口已关闭，上传已取消"))
				return
			}
			if len(a.lanPendingQueue) >= maxPendingLANUploads {
				checkErr = errors.New(i18n.T(lang, "待确认队列已满，请先在桌面端确认或忽略后再上传"))
				return
			}
			a.lanPendingQueue = append(a.lanPendingQueue, lanPendingUpload{
				session:  mySession,
				title:    prepared.Config.DisplayTitle(),
				count:    prepared.Config.ChannelCount,
				prepared: prepared,
			})
			a.syncLANPendingHead()
			a.lanError = ""
			if len(a.lanPendingQueue) > 1 {
				a.lanStatus = fmt.Sprintf(i18n.T(lang, "共有 %d 份上传待桌面端确认（当前：「%s」）"), len(a.lanPendingQueue), a.lanPendingTitle)
			} else {
				a.lanStatus = fmt.Sprintf(i18n.T(lang, "已收到「%s」（%d 个频道），请在桌面端点击确认导入"), a.lanPendingTitle, a.lanPendingCount)
			}
		})
		return checkErr
	})
	if err != nil {
		a.lanError = err.Error()
		a.lanURL = ""
		return
	}
	a.lanServer = srv
	a.lanURL = srv.URL()
}

func (a *app) confirmPendingLANUpload() {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	if a.lanConfirmBusy {
		return
	}
	a.syncLANPendingHead()
	if a.lanPendingPrepared == nil || a.lanPendingSession != a.lanSessionID {
		return
	}
	mySession := a.lanSessionID
	a.lanConfirmGen++
	myConfirmGen := a.lanConfirmGen
	prepared := a.lanPendingPrepared
	a.lanConfirmBusy = true
	a.lanError = ""
	onOK := func(saved *model.Config) {
		if a.lanSessionID != mySession || a.lanConfirmGen != myConfirmGen {
			return
		}
		a.lanConfirmBusy = false
		if len(a.lanPendingQueue) > 0 && a.lanPendingQueue[0].prepared == prepared {
			a.lanPendingQueue = a.lanPendingQueue[1:]
		}
		a.syncLANPendingHead()
		status := fmt.Sprintf(tr("已确认并导入「%s」（%d 个频道）"), saved.DisplayTitle(), saved.ChannelCount)
		if len(a.lanPendingQueue) > 0 {
			status = fmt.Sprintf(tr("已导入「%s」，还有 %d 份待确认"), saved.DisplayTitle(), len(a.lanPendingQueue))
		}
		a.lanStatus = status
		a.lanError = ""
		a.setNotice(status, false)
	}
	onErr := func(saveErr error) {
		if a.lanSessionID != mySession || a.lanConfirmGen != myConfirmGen {
			return
		}
		a.lanConfirmBusy = false
		a.syncLANPendingHead()
		a.lanError = tr("导入保存失败：") + saveErr.Error()
		a.setNotice(a.lanError, true)
	}
	if !a.hasDispatcher() {
		if a.store != nil {
			prepared.AutoAssignSeq = true
			prepared.Config.Selected = false
			if err := a.store.SavePreparedConfigWithDeps(prepared, nil); err != nil {
				onErr(err)
				return
			}
		} else if a.findConfigByID(prepared.Config.ID) == nil {
			prepared.Config.Seq = a.nextConfigSeq()
		}
		a.applyCommittedNewConfig(prepared.Config, false)
		onOK(prepared.Config)
		return
	}
	a.commitPreparedNewConfigAsync(prepared, onOK, onErr)
}

func (a *app) discardPendingLANUpload() {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	if a.lanConfirmBusy {
		return
	}
	if len(a.lanPendingQueue) > 0 {
		a.lanPendingQueue = a.lanPendingQueue[1:]
	}
	a.syncLANPendingHead()
	a.lanError = ""
	if len(a.lanPendingQueue) > 0 {
		a.lanStatus = fmt.Sprintf(tr("已忽略上一份上传，还有 %d 份待确认"), len(a.lanPendingQueue))
	} else {
		a.lanStatus = tr("已忽略该次上传，继续等待...")
	}
}

// stopLANUploadServer invalidates the session immediately and shuts down the HTTP server off the UI thread.
func (a *app) stopLANUploadServer() {
	a.lanSessionID++
	a.lanConfirmGen++
	a.lanModalOpen = false
	a.lanConfirmBusy = false
	a.lanPendingQueue = nil
	a.syncLANPendingHead()
	srv := a.lanServer
	a.lanServer = nil
	a.lanURL = ""
	if srv != nil {
		go func() {
			_ = srv.Close()
		}()
	}
}

func (a *app) openScanModal() {
	if a.scanConcurrency <= 0 {
		a.scanConcurrency = 8
	}
	if a.scanTimeout <= 0 {
		a.scanTimeout = 5
	}
	a.setScanErr("")
	// Do NOT release the save slot here: an "Add as Config" save that started before the
	// scanner was closed still owns its token until its writer goroutine finishes, and
	// reopening the scanner must not let a second save run concurrently (and create a
	// duplicate config). The generation bump below makes the old completion apply no UI
	// effect to the reopened scanner.
	a.bumpScanWinGen()
	a.scanModalOpen = true
	if a.hasScanWindow() {
		a.openScanWindow()
	}
}

func (a *app) requestDeleteConfig(cfg *model.Config) {
	if cfg == nil {
		return
	}
	a.deleteConfirmCfgID = cfg.ID
	a.deleteConfirmCfgTitle = cfg.DisplayTitle()
	a.deleteConfirmOpen = true
}

// favoriteEditSnapshotState holds the favorite row each Edit Favorite modal loaded, plus the
// whole favorites list as the modal showed it. The source row CASes the edit itself; the list
// lets a rename onto another favorite verify that the destination is still the row the user
// saw when the editor opened, not a row a backup restore replaced meanwhile.
type favoriteEditSnapshotState struct {
	source model.Favorite
	rows   []model.Favorite
}

// favoriteEditSnapshots holds, per app, the favorite state each Edit Favorite modal loaded.
// Saving CASes the stored row against it, so a backup restore (or another edit) that lands
// while the modal is open is reported instead of being overwritten with stale fields.
var (
	favoriteEditSnapMu sync.Mutex
	favoriteEditSnaps  = map[*app]favoriteEditSnapshotState{}
)

func (a *app) setFavoriteEditSnapshot(fav model.Favorite, rows []model.Favorite) {
	favoriteEditSnapMu.Lock()
	favoriteEditSnaps[a] = favoriteEditSnapshotState{source: fav, rows: rows}
	favoriteEditSnapMu.Unlock()
}

func (a *app) favoriteEditSnapshot() (model.Favorite, bool) {
	favoriteEditSnapMu.Lock()
	st, ok := favoriteEditSnaps[a]
	favoriteEditSnapMu.Unlock()
	return st.source, ok
}

// favoriteEditDestinationSnapshot returns the row the editor saw at key when it opened, or nil
// when the list it showed had no such row. A rename onto an identity that existed then may only
// merge while the stored destination still equals this snapshot.
func (a *app) favoriteEditDestinationSnapshot(key string) *model.Favorite {
	if key == "" {
		return nil
	}
	favoriteEditSnapMu.Lock()
	st, ok := favoriteEditSnaps[a]
	favoriteEditSnapMu.Unlock()
	if !ok {
		return nil
	}
	for i := range st.rows {
		if st.rows[i].Key != key {
			continue
		}
		cp := st.rows[i]
		cp.Channel = st.rows[i].Channel.Clone()
		return &cp
	}
	return nil
}

func (a *app) clearFavoriteEditSnapshot() {
	favoriteEditSnapMu.Lock()
	delete(favoriteEditSnaps, a)
	favoriteEditSnapMu.Unlock()
}

// snapshotFavoriteForEdit records the favorite row keyed favKey exactly as the edit modal
// loads it, plus the whole list behind it, so a later save can tell whether either end of a
// rename changed underneath the form.
func (a *app) snapshotFavoriteForEdit(favKey string) {
	for i := range a.favorites {
		if a.favorites[i].Key != favKey {
			continue
		}
		rows := make([]model.Favorite, len(a.favorites))
		for j := range a.favorites {
			rows[j] = model.Favorite{
				Key:       a.favorites[j].Key,
				Channel:   a.favorites[j].Channel.Clone(),
				Seq:       a.favorites[j].Seq,
				CreatedAt: a.favorites[j].CreatedAt,
			}
		}
		a.setFavoriteEditSnapshot(model.Favorite{
			Key:       a.favorites[i].Key,
			Channel:   a.favorites[i].Channel.Clone(),
			Seq:       a.favorites[i].Seq,
			CreatedAt: a.favorites[i].CreatedAt,
		}, rows)
		return
	}
	a.clearFavoriteEditSnapshot()
}

// reloadFavoritesAfterSave refreshes the in-memory favorites from SQLite (after a save or a
// conflict) and bumps the render revision, so the list always shows what is actually stored.
func (a *app) reloadFavoritesAfterSave() {
	if a.reloadFavoritesFromStore() != nil {
		return
	}
	a.favoritesRev++
}

// saveFavoriteChecked writes the edited favorite only while the stored row still matches the
// snapshot the modal loaded. Renaming a favorite onto another favorite's identity keeps its
// long-standing merge behavior, but only while BOTH the source and the destination still match
// the list the editor showed when it opened, so a backup restore that landed mid-edit is
// reported instead of clobbering either row. Both checks and the write share one transaction.
func (a *app) saveFavoriteChecked(origKey string, expected, updated model.Favorite) error {
	var destExpected *model.Favorite
	if updated.Key != "" && updated.Key != expected.Key {
		destExpected = a.favoriteEditDestinationSnapshot(updated.Key)
	}
	_, err := a.store.MergeOrUpdateFavoriteChecked(origKey, expected, updated, destExpected)
	return err
}

// editConfigOrigins holds, per app, the metadata snapshot the Edit Config form loaded. Saving
// CASes every metadata column the form writes against it, so a backup restore that changed the
// title (or any other metadata) while the form was open is reported instead of reverted.
var (
	editConfigOriginMu sync.Mutex
	editConfigOrigins  = map[*app]model.Config{}
)

func cloneConfigMetadataSnapshot(cfg *model.Config) model.Config {
	cp := *cfg
	cp.Headers = cloneStringMap(cfg.Headers)
	cp.MetaData = cloneStringMap(cfg.MetaData)
	cp.MergeSourceIDs = slices.Clone(cfg.MergeSourceIDs)
	// Channels and category lists are not written by a metadata edit; drop them so the
	// snapshot stays small and cannot keep a stale playlist alive.
	cp.Channels = nil
	cp.CategoryList = nil
	cp.BanCategoryList = nil
	return cp
}

func cloneStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	cp := make(map[string]string, len(m))
	for k, v := range m {
		cp[k] = v
	}
	return cp
}

func (a *app) setEditConfigOrigin(cfg *model.Config) {
	if cfg == nil {
		a.clearEditConfigOrigin()
		return
	}
	snap := cloneConfigMetadataSnapshot(cfg)
	editConfigOriginMu.Lock()
	editConfigOrigins[a] = snap
	editConfigOriginMu.Unlock()
}

func (a *app) editConfigOrigin() (model.Config, bool) {
	editConfigOriginMu.Lock()
	snap, ok := editConfigOrigins[a]
	editConfigOriginMu.Unlock()
	return snap, ok
}

func (a *app) clearEditConfigOrigin() {
	editConfigOriginMu.Lock()
	delete(editConfigOrigins, a)
	editConfigOriginMu.Unlock()
}

// Edit Channel form generation: every open gets a new monotonic generation, so an asynchronous
// logo picker that returns after the modal was reopened (even for the same channel) is stale.
var (
	editChModalGenMu sync.Mutex
	editChModalGens  = map[*app]uint64{}
	editChModalSeq   uint64
)

func (a *app) bumpEditChannelModalGen() uint64 {
	editChModalGenMu.Lock()
	editChModalSeq++
	editChModalGens[a] = editChModalSeq
	gen := editChModalSeq
	editChModalGenMu.Unlock()
	return gen
}

func (a *app) editChannelModalGen() uint64 {
	editChModalGenMu.Lock()
	gen := editChModalGens[a]
	editChModalGenMu.Unlock()
	return gen
}

func (a *app) openEditChannelModal(cfgID string, ch model.Channel, isFav bool) {
	a.bumpEditChannelModalGen()
	a.editChModalOpen = true
	a.editChIsFav = isFav
	a.editChCfgID = cfgID
	a.editChConfigRev = a.configRevs[cfgID]
	a.editChEntryID = ch.EntryID()
	a.editChOrigKey = ch.Key()
	if isFav {
		// Snapshot the stored row now: saving CASes against it so a restore that lands
		// while this modal is open is reported instead of overwritten.
		a.snapshotFavoriteForEdit(a.editChOrigKey)
	} else {
		a.clearFavoriteEditSnapshot()
	}
	a.editChOrigName = ch.Name()
	a.editChOrigURL = ch.URL()
	a.editChOrigGroup = ch.Group()
	a.editChOrigTvgID = ch.TvgID()
	a.editChOrigLogo = ch.TvgLogo()
	a.editChOrigStreamID = strings.TrimSpace(ch[model.KeyStreamID])
	a.editChOrigStalkerCmd = strings.TrimSpace(ch[model.KeyStalkerCmd])
	a.editChOrigSnap = ch.Clone()
	a.editChName = ch.Name()
	a.editChURL = ch.URL()
	a.editChGroup = ch.Group()
	a.editChTvgID = ch[model.KeyTvgID]
	a.editChTvgName = ch[model.KeyTvgName]
	a.editChLogo = ch[model.KeyTvgLogo]
	a.editChUA = ch[model.KeyHTTPUserAgent]
	a.editChReferer = ch[model.KeyHTTPReferrer]
	a.editChHeaders = ch[model.KeyHTTPHeader]
	a.editChCatchup = ch[model.KeyCatchup]
	a.editChCatchupSource = ch[model.KeyCatchupSource]
	a.editChHTTPProxy = ch[model.KeyHTTPProxy]
	a.editChSOCKS5Proxy = ch[model.KeySOCKS5Proxy]
	a.editChIsFusion = strings.TrimSpace(ch[model.KeyIsFusion]) == "1" || strings.TrimSpace(ch[model.KeyFusionAudio]) != ""
	a.editChFusionVideo = ch[model.KeyFusionVideo]
	if a.editChIsFusion && strings.TrimSpace(a.editChFusionVideo) == "" {
		a.editChFusionVideo = ch.URL()
	}
	a.editChFusionAudio = ch[model.KeyFusionAudio]
	a.editChVideoDelay = ch[model.KeyVideoDelay]
	a.editChAudioDelay = ch[model.KeyAudioDelay]
	a.editChError = ""
}

func (a *app) renderModals(c *ui.Context) {
	a.renderGuideModal(c)
	a.renderAddConfigModal(c)
	a.renderEditConfigModal(c)
	a.renderAddChannelModal(c)
	a.renderLANUploadModal(c)
	a.renderDeleteConfirmDialog(c)
	a.renderScanModal(c)
	a.renderEditChannelModal(c)
	a.renderCategoryManageModal(c)
	a.renderChannelDetailModal(c)
}

func (a *app) renderGuideModal(c *ui.Context) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	tk := lobeTokens(c)
	lobeModalKeyed(c, "modal-guide", &a.guideModalOpen, func() {
		title := a.guideModalTitle
		if title == "" {
			title = tr("如何开始?")
		}
		ui.Column(c).Width(modalClampedWidth(c, 440)).Gap(14).Children(func() {
			lobeModalHeader(c, title, false, "guide-close", tr("关闭"), func() {
				a.guideModalOpen = false
			})

			ui.Text(c, tr("点击「配置」页右上角添加按钮，导入 M3U/TXT 订阅、本地文件、Xtream Codes 或 Stalker Portal 直播源，即可播放直播、查看 EPG 节目单、回看、投屏及开启 AI 实时字幕。")).
				FontSize(13).TextColor(tk.TextSecondary)

			ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
				if action.Button(c.Key("guide-goto-cfg"), tr("前往配置中心"), action.ButtonProps{
					Variant: action.Default,
				}).Clicked() {
					a.guideModalOpen = false
					a.activeTab = "configs"
				}
				if action.Button(c.Key("guide-add-sub"), tr("添加订阅配置"), action.ButtonProps{
					Variant: action.Primary,
				}).Clicked() {
					a.guideModalOpen = false
					a.openAddConfigModal(0)
				}
			})
		})
	})
}

func (a *app) renderConfigDisplaySwitches(
	c *ui.Context,
	keyPrefix string,
	showAutoRefresh bool,
	autoRefresh *bool,
	refreshMins *float64,
	showPreviewSwitches bool,
	noPreview *bool,
	autoRefreshPreview *bool,
	showHideDelay bool,
	hideDelay *bool,
	hideBuiltinLogo *bool,
	hideGroup *bool,
	disabled bool,
) {
	tk := lobeTokens(c)
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	layout.Block(c, layout.BlockProps{
		Variant: layout.BlockOutlined,
	}).FillWidth().Radius(tk.BorderRadius).Padding(12, 14).Gap(8).Children(func() {
		ui.Text(c, tr("更新与显示")).FontSize(12.5).FontWeight(600).TextColor(tk.TextHeading)
		if showAutoRefresh {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Text(c, tr("自动刷新配置")).FontSize(12.5).TextColor(tk.Text).Grow(1)
				choice.Switch(c.Key(keyPrefix+"-auto-ref"), autoRefresh, choice.SwitchProps{Size: 0}).Disabled(disabled)
			})
			if *autoRefresh && refreshMins != nil {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Text(c, tr("刷新间隔（分钟）")).FontSize(11.5).TextColor(tk.TextDescription).Grow(1).MinWidth(0).SingleLine()
					lobeNumberInputSized(c.Key(keyPrefix+"-ref-mins"), refreshMins, 30, 1440, 30, 92, disabled)
				})
			}
		}
		if showPreviewSwitches {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Text(c, tr("关闭预览图")).FontSize(12.5).TextColor(tk.Text).Grow(1)
				choice.Switch(c.Key(keyPrefix+"-no-prev"), noPreview, choice.SwitchProps{Size: 0}).Disabled(disabled)
			})
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Text(c, tr("自动刷新预览图")).FontSize(12.5).TextColor(tk.Text).Grow(1)
				choice.Switch(c.Key(keyPrefix+"-auto-prev"), autoRefreshPreview, choice.SwitchProps{Size: 0}).Disabled(disabled || *noPreview)
			})
		}
		if showHideDelay {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Text(c, tr("关闭延迟检测")).FontSize(12.5).TextColor(tk.Text).Grow(1)
				choice.Switch(c.Key(keyPrefix+"-hide-delay"), hideDelay, choice.SwitchProps{Size: 0}).Disabled(disabled)
			})
		}
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Text(c, tr("关闭内置台标")).FontSize(12.5).TextColor(tk.Text).Grow(1)
			choice.Switch(c.Key(keyPrefix+"-hide-logo"), hideBuiltinLogo, choice.SwitchProps{Size: 0}).Disabled(disabled)
		})
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Text(c, tr("不显示分组")).FontSize(12.5).TextColor(tk.Text).Grow(1)
			choice.Switch(c.Key(keyPrefix+"-hide-grp"), hideGroup, choice.SwitchProps{Size: 0}).Disabled(disabled)
		})
	})
}

func (a *app) renderConfigAdvancedSection(
	c *ui.Context,
	keyPrefix string,
	open *bool,
	ua, referer, headers, epgURL, proxyChoice *string,
	showFetchConsent bool,
	fetchWithHeaders *bool,
	showProxy bool,
	disabled bool,
) {
	tk := lobeTokens(c)
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	winW, _ := c.Size()
	toggle := ui.ButtonBase(c.Key(keyPrefix+"-adv-btn")).Row().AlignItems(ui.Center).Gap(5).
		Padding(2, 4).Radius(tk.BorderRadiusXS).Cursor(ui.CursorPointer).Label(tr("高级设置"))
	if toggle.Hovered() {
		toggle.Background(tk.FillQuaternary)
	}
	toggle.Children(func() {
		chev := lucide.ChevronRight()
		if *open {
			chev = lucide.ChevronDown()
		}
		ui.Icon(c, chev).FontSize(13).TextColor(tk.TextSecondary)
		ui.Text(c, tr("高级设置")).FontSize(12.5).FontWeight(500).TextColor(tk.TextSecondary)
	})
	if toggle.Clicked() {
		*open = !*open
		// APTV Ch. 6.4.1 remembers the 高级设置 disclosure across add-config sheets; the edit
		// sheet has its own transient state and must not overwrite the persisted default.
		if open == &a.formAdvancedOpen {
			a.settings.addConfigAdvancedExpanded = *open
			if err := a.persistUIState(); err != nil {
				a.setNotice(tr("保存设置失败：")+err.Error(), true)
			}
			a.invalidateOtherWindows()
		}
	}
	if !*open {
		return
	}

	layout.Block(c, layout.BlockProps{
		Variant: layout.BlockOutlined,
	}).FillWidth().Radius(tk.BorderRadius).Padding(12, 14).Gap(10).Children(func() {
		configFormFieldRow(c, winW, func() {
			ui.Field(c.Key(keyPrefix+"-f-ua"), "User-Agent", func() {
				lobeInput(c.Key(keyPrefix+"-ua"), ua, tr("可选"), disabled, false)
			})
		}, func() {
			ui.Field(c.Key(keyPrefix+"-f-ref"), "Referer", func() {
				lobeInput(c.Key(keyPrefix+"-ref"), referer, tr("可选"), disabled, false)
			})
		})
		ui.Field(c.Key(keyPrefix+"-f-hdr"), tr("自定义 Header"), func() {
			lobeTextArea(c.Key(keyPrefix+"-hdr"), headers, tr("每行一条 Name: Value 或 Name=Value"), 2, 4, disabled, false)
		})
		if epgURL != nil {
			ui.Field(c.Key(keyPrefix+"-f-epg"), tr("专属 EPG 地址"), func() {
				lobeInput(c.Key(keyPrefix+"-epg"), epgURL, tr("可选，优先于全局 EPG"), disabled, false)
			})
		}
		if showFetchConsent && fetchWithHeaders != nil {
			choice.Checkbox(c.Key(keyPrefix+"-fetch-hdr"), fetchWithHeaders, tr("将以上请求头用于添加配置"), choice.CheckboxProps{}).Disabled(disabled)
		}
		if showProxy && proxyChoice != nil {
			// A named proxy can dangle while this form stays open (deleted in Settings, or
			// swapped away by a replace-mode restore). Normalise just that case, once, so
			// the picker never shows an unknown entry and a later save cannot re-bind it;
			// a live selection is left exactly as bound, never rewritten during render.
			choiceVal := a.resolveNamedProxyChoice(*proxyChoice)
			if choiceVal != *proxyChoice {
				*proxyChoice = choiceVal
			}
			opts := a.buildProxySelectOptions()
			ui.Field(c.Key(keyPrefix+"-f-proxy"), tr("配置专属代理"), func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Column(c).Grow(1).MinWidth(0).Children(func() {
						if lobeSelectOptions(c.Key(keyPrefix+"-proxy"), &choiceVal, opts, 0, disabled) {
							*proxyChoice = choiceVal
						}
					})
					if action.Button(c.Key(keyPrefix+"-add-proxy"), tr("+ 添加代理"), action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Disabled(disabled).Clicked() {
						a.openNewProxySheet()
						a.openSettingsWindow()
					}
				})
			})
		}
	})
}

// configFormWindowView renders the independent Add / Edit Config window (matching real APTV).
func (a *app) configFormWindowView(c *ui.Context) {
	_ = applyAPTVTheme(c, false, a.settings.appearance)
	tk := lobeTokens(c)
	c.Root().Background(tk.BgLayout)
	_, winH := c.Size()
	maxBodyH := float32(430)
	if winH > 0 {
		maxBodyH = max(220, winH-110)
	}
	// The form window has no MyGo Modal chrome around it, so it owns its own Esc and
	// Cmd/Ctrl+Enter.
	c.OnWindowShortcut(0, ui.KeyEscape, func() {
		// The duplicate-config confirmation above this form owns Escape itself.
		if a.duplicateConfigPromptOpen() {
			return
		}
		switch {
		case a.addModalOpen:
			a.closeAddConfigModal()
		case a.editCfgModalOpen:
			a.closeEditConfigModal()
		}
	})
	c.OnWindowShortcut(ui.Cmd, ui.KeyEnter, a.submitConfigForm)
	ui.Column(c.Key("cfg-form-win-root")).Fill().Padding(16, 20, 18, 20).Gap(12).Children(func() {
		if a.addModalOpen {
			a.renderAddConfigFormBody(c, maxBodyH)
		} else if a.editCfgModalOpen {
			a.renderEditConfigFormBody(c, maxBodyH)
		}
	})
	a.renderDuplicateConfigAlert(c)
	a.flushToasts(c)
}

func (a *app) renderAddConfigFormBody(c *ui.Context, maxBodyH float32) {
	curTitle := addConfigFormTitle(a.settings.language, a.addTabIndex)
	lobeModalHeader(c, curTitle, a.addModalBusy, "add-cfg-close", i18n.T(a.settings.language, "取消"), func() {
		a.closeAddConfigModal()
	})

	switch a.addTabIndex {
	case 0:
		a.renderAddRemoteForm(c, maxBodyH)
	case 1:
		a.renderAddLocalPasteForm(c, maxBodyH)
	case 2:
		a.renderAddBlankForm(c, maxBodyH)
	case 3:
		a.renderAddMergeForm(c, maxBodyH)
	case 4:
		a.renderAddXtreamForm(c, maxBodyH)
	case 5:
		a.renderAddStalkerForm(c, maxBodyH)
	}
}

func (a *app) renderAddConfigModal(c *ui.Context) {
	if a.hasConfigFormWindow() {
		return
	}
	// Headless / fallback modal when no independent window host is wired.
	winW, winH := c.Size()
	modalW := float32(660)
	if winW > 0 && winW-64 < modalW {
		modalW = max(460, winW-64)
	}
	maxBodyH := float32(430)
	if winH > 0 && winH-160 < maxBodyH {
		maxBodyH = max(210, winH-160)
	}

	m := lobeModalKeyed(c, "modal-add-cfg", &a.addModalOpen, func() {
		c.OnWindowShortcut(ui.Cmd, ui.KeyEnter, a.submitConfigForm)
		ui.Column(c).Width(modalW).Gap(12).Children(func() {
			a.renderAddConfigFormBody(c, maxBodyH)
		})
	})
	if m.Dismissed() {
		a.closeAddConfigModal()
	}
	a.renderDuplicateConfigAlert(c)
}

func (a *app) renderAddRemoteForm(c *ui.Context, maxBodyH float32) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	tk := lobeTokens(c)
	winW, _ := c.Size()
	probe := a.addLinkProbeView()
	layout.ScrollArea(c.Key("add-remote-scroll"), layout.ScrollAreaProps{}, func() {
		ui.Column(c).FillWidth().Gap(12).Padding(0, 4, 4, 0).Children(func() {
			configFormColumns(c, winW, func() {
				ui.Field(c.Key("f-remote-url"), tr("订阅地址 *"), func() {
					ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
						var in ui.Element
						ui.Column(c).Grow(1).MinWidth(0).Children(func() {
							in = lobeInput(c.Key("form-remote-url"), &a.formURL, tr("支持 M3U / TXT 远程地址"), a.addModalBusy, a.formError != "")
						})
						clearOnChange(in, &a.formError)
						if in.Changed() {
							a.setAddLinkProbe(modalLinkProbe{})
						}
						if !a.addModalBusy && in.Submitted() {
							a.submitRemoteConfig()
						}
						if action.Button(c.Key("form-remote-detect"), tr("检测链接"), action.ButtonProps{
							Variant: action.Default,
							Size:    theme.Small,
						}).Disabled(a.addModalBusy || probe.checking).Clicked() {
							a.detectRemoteLinkAsync()
						}
					})
				}).Error(a.formError)

				switch {
				case probe.checking:
					ui.Text(c, tr("正在检测链接...")).FontSize(12).TextColor(tk.TextDescription).SingleLine()
				case probe.kind == source.SniffOutcomeSingleStream:
					layout.Block(c, layout.BlockProps{
						Variant: layout.BlockFilled,
					}).FillWidth().Padding(8, 10).Children(func() {
						ui.Column(c).FillWidth().Gap(6).Children(func() {
							ui.Text(c, tr("该链接是单个直播流，不是订阅播放列表")).FontSize(12).TextColor(tk.Text).SingleLine()
							if probe.detail != "" {
								ui.Text(c, probe.detail).FontSize(11).TextColor(tk.TextDescription).SingleLine()
							}
							ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Wrap().Children(func() {
								if action.Button(c.Key("smart-add-play"), tr("立即播放"), action.ButtonProps{
									Variant: action.Default,
									Size:    theme.Small,
								}).Clicked() {
									a.playSmartSingleStream()
								}
								if action.Button(c.Key("smart-add-save"), tr("存为单频道配置"), action.ButtonProps{
									Variant: action.Primary,
									Size:    theme.Small,
								}).Clicked() {
									a.saveSmartSingleStreamConfig()
								}
								// APTV Ch. 4.2: the user may override the sniffer and still
								// import the address as a subscription.
								if action.Button(c.Key("smart-add-as-sub"), tr("继续按订阅添加"), action.ButtonProps{
									Variant: action.Text,
									Size:    theme.Small,
								}).Clicked() {
									a.submitRemoteConfigAsSubscription()
								}
							})
						})
					})
				case probe.kind == source.SniffOutcomePlaylist:
					layout.Block(c, layout.BlockProps{
						Variant: layout.BlockFilled,
					}).FillWidth().Padding(8, 10).Children(func() {
						ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
							ui.Text(c, tr("检测到订阅播放列表，可直接保存")).FontSize(12).TextColor(tk.Text).Grow(1)
							if probe.detail != "" {
								ui.Text(c, probe.detail).FontSize(11).TextColor(tk.TextDescription).SingleLine().Shrink(0)
							}
						})
					})
				}

				if probe.url == "" && strings.TrimSpace(a.formURL) != "" && !a.addModalBusy {
					det := source.DetectURL(a.formURL)
					dismissNotice := func() {
						// A probe carrying this URL without a kind suppresses the detection
						// notice until the address changes (APTV Ch. 4.2 secondary actions).
						a.setAddLinkProbe(modalLinkProbe{url: strings.TrimSpace(a.formURL)})
					}
					convertToXtream := func(kindCopy string) {
						ui.Text(c, tr(kindCopy)).FontSize(12).TextColor(tk.Text).Grow(1)
						if action.Button(c.Key("convert-xtream"), tr("转换为 Xtream（获取全部频道）"), action.ButtonProps{
							Variant: action.Default,
							Size:    theme.Small,
						}).Clicked() {
							a.addTabIndex = 4
							a.formURL = det.ServerURL
							a.formUsername = det.Username
							a.formPassword = det.Password
							if a.formTitle == "" {
								a.formTitle = det.Title
							}
							a.formError = ""
						}
					}
					switch det.Kind {
					case source.URLKindXtreamList:
						// get.php?username=&password= serves the whole panel: convert, or keep
						// importing the response as a plain subscription.
						layout.Block(c, layout.BlockProps{
							Variant: layout.BlockFilled,
						}).FillWidth().Padding(8, 10).Children(func() {
							ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
								convertToXtream("检测到 Xtream Codes 配置")
								if action.Button(c.Key("keep-as-subscription"), tr("仍按订阅添加"), action.ButtonProps{
									Variant: action.Text,
									Size:    theme.Small,
								}).Clicked() {
									// Same address, no Xtream conversion: import the response as a
									// plain subscription exactly as a normal add would (APTV Ch. 4.2).
									a.submitRemoteConfigAsSubscription()
								}
							})
						})
					case source.URLKindXtreamChannel:
						// /live/user/pass/id.ts is one channel; converting reaches the whole panel.
						layout.Block(c, layout.BlockProps{
							Variant: layout.BlockFilled,
						}).FillWidth().Padding(8, 10).Children(func() {
							ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
								convertToXtream("检测到 Xtream Codes 频道地址")
								if action.Button(c.Key("keep-as-subscription"), tr("不转换"), action.ButtonProps{
									Variant: action.Text,
									Size:    theme.Small,
								}).Clicked() {
									dismissNotice()
								}
							})
						})
					case source.URLKindSingleChannel:
						if m3u.IsSupportedStreamURL(strings.TrimSpace(a.formURL)) {
							layout.Block(c, layout.BlockProps{
								Variant: layout.BlockFilled,
							}).FillWidth().Padding(8, 10).Children(func() {
								ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
									ui.Text(c, tr("检测到单频道地址")).FontSize(12).TextColor(tk.Text).Grow(1)
									if action.Button(c.Key("convert-blank"), tr("存为空白配置"), action.ButtonProps{
										Variant: action.Default,
										Size:    theme.Small,
									}).Clicked() {
										rawStream := strings.TrimSpace(a.formURL)
										if !m3u.IsSupportedStreamURL(rawStream) {
											a.formError = tr("请输入有效的直播流地址（请检查协议和端口）")
											return
										}
										title := strings.TrimSpace(a.formTitle)
										if title == "" {
											title = det.Title
										}
										ch := model.Channel{model.KeyName: title, model.KeyURL: rawStream}
										cfg := source.NewBlankConfig(title, &ch)
										a.applyFormOptionsToConfig(cfg, true)
										if err := a.saveAndActivateConfig(cfg, false); err != nil {
											a.formError = tr("保存失败：") + err.Error()
											return
										}
										a.closeAddConfigModal()
										a.setNotice(tr("已添加空白配置「")+cfg.DisplayTitle()+"」", false)
									}
								})
							})
						}
					}
				}

				ui.Field(c.Key("f-remote-title"), tr("配置名称"), func() {
					clearOnChange(lobeInput(c.Key("form-remote-title"), &a.formTitle, tr("留空自动命名"), a.addModalBusy, false), &a.formError)
				})
			}, func() {
				a.renderConfigDisplaySwitches(c, "add-rem", true, &a.formAutoRefresh, &a.formRefreshMins,
					true, &a.formNoPreview, &a.formAutoRefreshPreview, true, &a.formHideDelay,
					&a.formHideBuiltinLogo, &a.formHideGroup, a.addModalBusy)
			})

			a.renderConfigAdvancedSection(c, "add-rem", &a.formAdvancedOpen,
				&a.formUA, &a.formReferer, &a.formHeaders, &a.formEPGURL, &a.formProxyChoice,
				true, &a.formFetchWithHeaders, true, a.addModalBusy)
		})
	}).FillWidth().MaxHeight(maxBodyH)

	ui.Row(c).Justify(ui.End).Gap(8).Shrink(0).Children(func() {
		lbl := tr("保存")
		if a.addModalBusy {
			lbl = tr("正在验证...")
		}
		if action.Button(c.Key("submit-remote"), lbl, action.ButtonProps{
			Variant: action.Primary,
		}).Disabled(a.addModalBusy).Clicked() {
			a.submitRemoteConfig()
		}
	})
}

func (a *app) renderAddLocalPasteForm(c *ui.Context, maxBodyH float32) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	layout.ScrollArea(c.Key("add-local-scroll"), layout.ScrollAreaProps{}, func() {
		ui.Column(c).FillWidth().Gap(10).Padding(0, 4, 4, 0).Children(func() {
			ui.Field(c.Key("f-local-title"), tr("配置名称"), func() {
				clearOnChange(lobeInput(c.Key("form-local-title"), &a.formTitle, tr("例如：本地直播源"), a.addModalBusy, false), &a.formError)
			})
			ui.Field(c.Key("f-local-paste"), tr("M3U / TXT 内容"), func() {
				clearOnChange(lobeTextArea(c.Key("form-local-paste"), &a.formPasteText, "#EXTM3U\n#EXTINF:-1,CCTV-1\nhttp://...", 6, 10, a.addModalBusy, a.formError != ""), &a.formError)
			}).Error(a.formError)
		})
	}).FillWidth().MaxHeight(maxBodyH)

	ui.Row(c).AlignItems(ui.Center).Gap(8).Shrink(0).Children(func() {
		if action.Button(c.Key("local-pick-file"), tr("选择本地文件..."), action.ButtonProps{
			Variant: action.Default,
		}).Disabled(a.addModalBusy).Clicked() {
			a.importLocalFileDialogAsync(true)
		}
		ui.Spacer(c)
		lbl := tr("导入")
		if a.addModalBusy {
			lbl = tr("正在解析...")
		}
		if action.Button(c.Key("submit-local-paste"), lbl, action.ButtonProps{
			Variant: action.Primary,
		}).Disabled(a.addModalBusy).Clicked() {
			a.submitLocalPasteConfig()
		}
	})
}

func (a *app) submitLocalPasteConfig() {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	raw := a.formPasteText
	if strings.TrimSpace(raw) == "" {
		a.formError = tr("请粘贴 M3U/TXT 内容或点击选择本地文件")
		return
	}
	title := a.formTitle
	myGen := a.addModalGen
	seq := a.nextConfigSeq()
	a.formError = ""
	a.addModalBusy = true

	go func() {
		cfg, parseErr := source.ImportLocalBytes(title, []byte(raw))
		var prepared *store.PreparedConfigSave
		if parseErr == nil {
			cfg.ID = store.NewID("cfg")
			cfg.Seq = seq
			cfg.Selected = true
			prepared, parseErr = store.PrepareConfigSaveNormalized(cfg)
		}
		a.dispatch(func() {
			if a.addModalGen != myGen || !a.addModalOpen {
				return
			}
			if parseErr != nil {
				a.addModalBusy = false
				a.formError = parseErr.Error()
				return
			}
			a.commitPreparedNewConfigAsync(prepared, func(saved *model.Config) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.closeAddConfigModal()
				}
				a.setNotice(fmt.Sprintf(tr("已导入本地配置「%s」（%d 个频道）"), saved.DisplayTitle(), saved.ChannelCount), false)
			}, func(err error) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.addModalBusy = false
					a.formError = tr("保存失败：") + err.Error()
				}
			})
		})
	}()
}

func (a *app) renderAddBlankForm(c *ui.Context, maxBodyH float32) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	winW, _ := c.Size()
	layout.ScrollArea(c.Key("add-blank-scroll"), layout.ScrollAreaProps{}, func() {
		ui.Column(c).FillWidth().Gap(12).Padding(0, 4, 4, 0).Children(func() {
			configFormColumns(c, winW, func() {
				ui.Field(c.Key("f-blank-title"), tr("配置名称 *"), func() {
					clearOnChange(lobeInput(c.Key("form-blank-title"), &a.formTitle, tr("例如：自建频道"), false, a.formError != ""), &a.formError)
				}).Error(a.formError)
			}, func() {
				a.renderConfigDisplaySwitches(c, "add-blk", false, nil, nil,
					true, &a.formNoPreview, &a.formAutoRefreshPreview, true, &a.formHideDelay,
					&a.formHideBuiltinLogo, &a.formHideGroup, false)
			})
			a.renderConfigAdvancedSection(c, "add-blk", &a.formAdvancedOpen,
				&a.formUA, &a.formReferer, &a.formHeaders, &a.formEPGURL, &a.formProxyChoice,
				false, nil, true, false)
		})
	}).FillWidth().MaxHeight(maxBodyH)

	ui.Row(c).Justify(ui.End).Shrink(0).Children(func() {
		if action.Button(c.Key("submit-blank"), tr("创建"), action.ButtonProps{
			Variant: action.Primary,
		}).Clicked() {
			a.submitBlankConfig()
		}
	})
}

// submitBlankConfig creates the blank config of the 添加空白配置 form, shared by the
// form's primary button and its Cmd/Ctrl+Enter shortcut.
func (a *app) submitBlankConfig() {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	cfg := source.NewBlankConfig(a.formTitle, nil)
	a.applyFormOptionsToConfig(cfg, true)
	if err := a.saveAndActivateConfig(cfg, false); err != nil {
		a.formError = err.Error()
		return
	}
	a.closeAddConfigModal()
	a.setNotice(tr("已创建空白配置「")+cfg.DisplayTitle()+"」", false)
}

func (a *app) renderAddMergeForm(c *ui.Context, maxBodyH float32) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	tk := lobeTokens(c)
	winW, _ := c.Size()
	layout.ScrollArea(c.Key("add-merge-scroll"), layout.ScrollAreaProps{}, func() {
		ui.Column(c).FillWidth().Gap(12).Padding(0, 4, 4, 0).Children(func() {
			configFormColumns(c, winW, func() {
				ui.Field(c.Key("f-merge-title"), tr("配置名称"), func() {
					clearOnChange(lobeInput(c.Key("form-merge-title"), &a.formTitle, tr("例如：聚合配置"), a.addModalBusy, a.formError != ""), &a.formError)
				}).Error(a.formError)

				ui.Field(c.Key("f-merge-src"), tr("选择要聚合的配置（按选择顺序优先）"), func() {
					ui.Column(c).FillWidth().Gap(6).Children(func() {
						field.SearchBar(c.Key("merge-src-search"), &a.mergeSearchQuery, field.SearchBarProps{
							Placeholder: tr("搜索配置"),
							Variant:     field.InputOutlined,
							Size:        theme.Small,
						}).Label(tr("搜索来源配置"))
						layout.Block(c, layout.BlockProps{
							Variant: layout.BlockFilled,
						}).FillWidth().Radius(tk.BorderRadius).Clip().Children(func() {
							layout.ScrollArea(c.Key("merge-src-scroll"), layout.ScrollAreaProps{}, func() {
								ui.Column(c).FillWidth().Padding(8, 10).Gap(6).Children(func() {
									q := strings.TrimSpace(strings.ToLower(a.mergeSearchQuery))
									count := 0
									for _, cfg := range a.configs {
										if cfg.Archive || cfg.Type == model.ConfigTypeMerge {
											continue
										}
										if q != "" && !strings.Contains(strings.ToLower(cfg.DisplayTitle()), q) {
											continue
										}
										count++
										checked := slices.Contains(a.mergeSelectedIDs, cfg.ID)
										label := fmt.Sprintf(tr("%s（%d 频道）"), cfg.DisplayTitle(), cfg.ChannelCount)
										if idx := slices.Index(a.mergeSelectedIDs, cfg.ID); idx >= 0 {
											label = fmt.Sprintf("[%d] %s", idx+1, label)
										}
										cb := choice.Checkbox(c.Key("merge-cb-"+cfg.ID), &checked, label, choice.CheckboxProps{}).Disabled(a.addModalBusy)
										if cb.Changed() {
											if checked {
												a.mergeSelectedIDs = append(a.mergeSelectedIDs, cfg.ID)
											} else {
												a.mergeSelectedIDs = slices.DeleteFunc(a.mergeSelectedIDs, func(id string) bool { return id == cfg.ID })
											}
										}
									}
									if count == 0 {
										ui.Text(c, tr("暂无可聚合的非归档配置")).FontSize(12).TextColor(tk.TextDescription)
									}
								})
							}).FillWidth().Height(150)
						})
					})
				})
			}, func() {
				a.renderConfigDisplaySwitches(c, "add-mrg", true, &a.formAutoRefresh, &a.formRefreshMins,
					true, &a.formNoPreview, &a.formAutoRefreshPreview, true, &a.formHideDelay,
					&a.formHideBuiltinLogo, &a.formHideGroup, a.addModalBusy)
			})
			a.renderConfigAdvancedSection(c, "add-mrg", &a.formAdvancedOpen,
				&a.formUA, &a.formReferer, &a.formHeaders, &a.formEPGURL, nil,
				false, nil, false, a.addModalBusy)
		})
	}).FillWidth().MaxHeight(maxBodyH)

	ui.Row(c).Justify(ui.End).Shrink(0).Children(func() {
		lbl := tr("保存")
		if a.addModalBusy {
			lbl = tr("正在聚合...")
		}
		if action.Button(c.Key("submit-merge"), lbl, action.ButtonProps{
			Variant: action.Primary,
		}).Disabled(a.addModalBusy).Clicked() {
			a.submitMergeConfigAsync()
		}
	})
}

// resolveNamedProxyChoice normalises a config-form proxy selection. A named proxy that
// no longer exists (deleted in Settings while the form stayed open) resolves to "" so
// the saved config follows the global proxy instead of keeping a dangling binding that
// would later fail playback with "配置绑定的代理 … 不存在或已被删除" (Round 56).
func (a *app) resolveNamedProxyChoice(raw string) string {
	id := strings.TrimSpace(raw)
	if id == "" || id == proxyChoiceDirect {
		return id
	}
	if _, ok := a.userProxyByID(id); !ok {
		return ""
	}
	return id
}

// rebindPreparedConfigProxy re-resolves the named proxy an in-flight Add Config was bound to
// when its fetch started. The proxy may have been deleted in Settings while the fetch ran, and
// the prepared snapshot still carries its ID, so the binding is re-resolved on the UI thread
// right before the commit: a deleted proxy clears ProxyID and the new config follows the global
// proxy instead of being saved with a dangling binding (Round 56).
func (a *app) rebindPreparedConfigProxy(prepared *store.PreparedConfigSave) {
	if prepared == nil || prepared.Config == nil {
		return
	}
	prepared.Config.ProxyID = a.resolveNamedProxyChoice(prepared.Config.ProxyID)
}

func (a *app) applyFormOptionsToConfig(cfg *model.Config, allowProxy bool) {
	if cfg == nil {
		return
	}
	cfg.Headers = combineStandardHeaders(a.formUA, a.formReferer, a.formHeaders)
	cfg.EPGURL = strings.TrimSpace(a.formEPGURL)
	cfg.AutoRefresh = a.formAutoRefresh
	if mins := int(a.formRefreshMins); mins >= 30 {
		cfg.RefreshInterval = mins
	}
	cfg.NoPreview = a.formNoPreview || cfg.Type == model.ConfigTypeStalker
	cfg.AutoRefreshPreview = !cfg.NoPreview && a.formAutoRefreshPreview
	cfg.HideDelay = a.formHideDelay
	cfg.SetHideBuiltinLogo(a.formHideBuiltinLogo)
	cfg.SetHideGroup(a.formHideGroup)
	cfg.SetFetchWithHeaders(a.formFetchWithHeaders)
	if allowProxy {
		if a.formProxyChoice == proxyChoiceDirect {
			cfg.ProxyID = ""
			cfg.SetDirectProxy(true)
		} else {
			cfg.ProxyID = a.resolveNamedProxyChoice(a.formProxyChoice)
			cfg.SetDirectProxy(false)
		}
	}
}

func (a *app) submitMergeConfigAsync() {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	if len(a.mergeSelectedIDs) == 0 {
		a.formError = tr("请至少选择一个配置进行聚合")
		return
	}
	title := a.formTitle
	selectedIDs := make([]string, 0, len(a.mergeSelectedIDs))
	seenSelected := make(map[string]struct{}, len(a.mergeSelectedIDs))
	for _, id := range a.mergeSelectedIDs {
		if _, dup := seenSelected[id]; dup {
			continue
		}
		seenSelected[id] = struct{}{}
		selectedIDs = append(selectedIDs, id)
	}
	myGen := a.addModalGen
	seq := a.nextConfigSeq()
	srcSnaps := make([]*model.Config, 0, len(selectedIDs))
	startDepRevs := make(map[string]uint64, len(selectedIDs))
	for _, id := range selectedIDs {
		c := a.findConfigByID(id)
		if c == nil || c.Archive || c.Type == model.ConfigTypeMerge {
			a.formError = tr("所选来源配置中存在已归档或已删除的配置，请重新选择")
			return
		}
		srcSnaps = append(srcSnaps, shallowCloneConfig(c))
		startDepRevs[id] = a.configRevs[id]
	}
	// Capture display/header options on UI thread before launching worker goroutine.
	optDraft := &model.Config{Type: model.ConfigTypeMerge}
	a.applyFormOptionsToConfig(optDraft, false)

	a.formError = ""
	a.addModalBusy = true
	st := a.store

	if st != nil {
		if !a.beginStoreWrite() {
			a.addModalBusy = false
			return
		}
	}
	go func() {
		var buildErr error
		if st != nil {
			defer a.endStoreWrite()
			for i, s := range srcSnaps {
				// A cold-start member is a metadata summary with no channels in memory, and an
				// unchanged member's rev matches SQLite. Comparing revisions alone would then
				// merge zero channels from it. Always load the full persisted row, so every
				// selected member contributes its real channel list (and the CAS below pins
				// the revision it was actually read at).
				fresh, getErr := st.GetConfig(s.ID)
				if getErr != nil {
					if errors.Is(getErr, sql.ErrNoRows) {
						buildErr = store.ErrConfigConflict
					} else {
						buildErr = getErr
					}
					break
				}
				if fresh.Archive || fresh.Type == model.ConfigTypeMerge {
					buildErr = store.ErrConfigConflict
					break
				}
				fresh.NormalizeDefaults()
				srcSnaps[i] = fresh
			}
		}
		var cfg *model.Config
		var prepared *store.PreparedConfigSave
		var expectedDeps map[string]store.ExpectedDepState
		if buildErr == nil {
			expectedDeps = make(map[string]store.ExpectedDepState, len(srcSnaps))
			for _, s := range srcSnaps {
				expectedDeps[s.ID] = store.ExpectedDepState{Exists: true, Archive: false, Rev: s.Rev}
			}
			cfg, buildErr = source.NewMergeConfig(title, selectedIDs, srcSnaps)
		}
		if buildErr == nil && len(cfg.MergeSourceIDs) != len(selectedIDs) {
			buildErr = store.ErrConfigConflict
		}
		if buildErr == nil {
			cfg.ID = store.NewID("cfg")
			cfg.Seq = seq
			cfg.Selected = true
			cfg.Headers = optDraft.Headers
			cfg.EPGURL = optDraft.EPGURL
			cfg.AutoRefresh = optDraft.AutoRefresh
			cfg.RefreshInterval = optDraft.RefreshInterval
			cfg.NoPreview = optDraft.NoPreview
			cfg.AutoRefreshPreview = optDraft.AutoRefreshPreview
			cfg.HideDelay = optDraft.HideDelay
			cfg.MetaData = optDraft.MetaData
			prepared, buildErr = store.PrepareConfigSaveNormalized(cfg)
		}
		a.dispatch(func() {
			if a.addModalGen != myGen || !a.addModalOpen {
				return
			}
			if buildErr != nil {
				a.addModalBusy = false
				if errors.Is(buildErr, store.ErrConfigConflict) {
					a.formError = tr("所选来源配置在聚合期间已变更、归档或删除，请重试")
				} else {
					a.formError = buildErr.Error()
				}
				return
			}
			for depID, want := range expectedDeps {
				cur := a.findConfigByID(depID)
				if cur == nil || cur.Archive || cur.Type == model.ConfigTypeMerge ||
					(st == nil && (a.configRevs[depID] != startDepRevs[depID] || cur.Rev != want.Rev)) {
					a.addModalBusy = false
					a.formError = tr("所选来源配置在聚合期间已变更、归档或删除，请重试")
					return
				}
			}
			a.commitPreparedNewConfigWithDepsAsync(prepared, expectedDeps, func(saved *model.Config) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.closeAddConfigModal()
				}
				a.setNotice(fmt.Sprintf(tr("已创建聚合配置「%s」（%d 个频道）"), saved.DisplayTitle(), saved.ChannelCount), false)
			}, func(saveErr error) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.addModalBusy = false
					if errors.Is(saveErr, store.ErrConfigConflict) {
						a.formError = tr("所选来源配置在聚合期间已变更、归档或删除，请重试")
					} else {
						a.formError = tr("保存失败：") + saveErr.Error()
					}
				}
			})
		})
	}()
}

func (a *app) renderAddXtreamForm(c *ui.Context, maxBodyH float32) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	winW, _ := c.Size()
	layout.ScrollArea(c.Key("add-xt-scroll"), layout.ScrollAreaProps{}, func() {
		ui.Column(c).FillWidth().Gap(12).Padding(0, 4, 4, 0).Children(func() {
			configFormColumns(c, winW, func() {
				// Matches real APTV 06-xtream-top.png: Server, Username, Password first, optional Name last.
				ui.Field(c.Key("f-xt-url"), tr("服务地址 *"), func() {
					in := lobeInput(c.Key("form-xt-url"), &a.formURL, tr("http://域名或IP:端口"), a.addModalBusy, a.formError != "")
					clearOnChange(in, &a.formError)
					if !a.addModalBusy && in.Submitted() {
						a.submitXtreamConfig()
					}
				}).Error(a.formError)
				ui.Field(c.Key("f-xt-user"), tr("用户名 *"), func() {
					in := lobeInput(c.Key("form-xt-user"), &a.formUsername, "username", a.addModalBusy, false)
					clearOnChange(in, &a.formError)
					if !a.addModalBusy && in.Submitted() {
						a.submitXtreamConfig()
					}
				})
				ui.Field(c.Key("f-xt-pass"), tr("密码 *"), func() {
					in := lobePasswordInput(c.Key("form-xt-pass"), &a.formPassword, "password", a.addModalBusy, false)
					clearOnChange(in, &a.formError)
					if !a.addModalBusy && in.Submitted() {
						a.submitXtreamConfig()
					}
				})
				ui.Field(c.Key("f-xt-title"), tr("配置名称"), func() {
					clearOnChange(lobeInput(c.Key("form-xt-title"), &a.formTitle, tr("可选"), a.addModalBusy, false), &a.formError)
				})
			}, func() {
				a.renderConfigDisplaySwitches(c, "add-xt", true, &a.formAutoRefresh, &a.formRefreshMins,
					true, &a.formNoPreview, &a.formAutoRefreshPreview, true, &a.formHideDelay,
					&a.formHideBuiltinLogo, &a.formHideGroup, a.addModalBusy)
			})
			a.renderConfigAdvancedSection(c, "add-xt", &a.formAdvancedOpen,
				&a.formUA, &a.formReferer, &a.formHeaders, &a.formEPGURL, &a.formProxyChoice,
				true, &a.formFetchWithHeaders, true, a.addModalBusy)
		})
	}).FillWidth().MaxHeight(maxBodyH)

	ui.Row(c).Justify(ui.End).Shrink(0).Children(func() {
		lbl := tr("保存")
		if a.addModalBusy {
			lbl = tr("正在连接...")
		}
		if action.Button(c.Key("submit-xtream"), lbl, action.ButtonProps{
			Variant: action.Primary,
		}).Disabled(a.addModalBusy).Clicked() {
			a.submitXtreamConfig()
		}
	})
}

func (a *app) renderAddStalkerForm(c *ui.Context, maxBodyH float32) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	tk := lobeTokens(c)
	winW, _ := c.Size()
	layout.ScrollArea(c.Key("add-sp-scroll"), layout.ScrollAreaProps{}, func() {
		ui.Column(c).FillWidth().Gap(12).Padding(0, 4, 4, 0).Children(func() {
			configFormColumns(c, winW, func() {
				// Matches real APTV 07-stalker-top.png: Portal URL, MAC first, optional Name last.
				ui.Field(c.Key("f-sp-url"), tr("Portal 地址 *"), func() {
					in := lobeInput(c.Key("form-sp-url"), &a.formURL, "http://portal.example.com/c/", a.addModalBusy, a.formError != "")
					clearOnChange(in, &a.formError)
					if !a.addModalBusy && in.Submitted() {
						a.submitStalkerConfig()
					}
				}).Error(a.formError)
				ui.Field(c.Key("f-sp-mac"), tr("MAC 地址 *"), func() {
					in := lobeInput(c.Key("form-sp-mac"), &a.formMAC, "00:1A:79:XX:XX:XX", a.addModalBusy, false)
					clearOnChange(in, &a.formError)
					if !a.addModalBusy && in.Submitted() {
						a.submitStalkerConfig()
					}
				})
				ui.Field(c.Key("f-sp-title"), tr("配置名称"), func() {
					clearOnChange(lobeInput(c.Key("form-sp-title"), &a.formTitle, tr("可选"), a.addModalBusy, false), &a.formError)
				})
			}, func() {
				ui.Column(c).FillWidth().Gap(8).Children(func() {
					a.renderConfigDisplaySwitches(c, "add-sp", true, &a.formAutoRefresh, &a.formRefreshMins,
						false, nil, nil, false, nil, &a.formHideBuiltinLogo, &a.formHideGroup, a.addModalBusy)
					ui.Text(c, tr("Stalker Portal 协议限制：默认关闭实时预览图。")).FontSize(11).TextColor(tk.TextDescription)
				})
			})
			a.renderConfigAdvancedSection(c, "add-sp", &a.formAdvancedOpen,
				&a.formUA, &a.formReferer, &a.formHeaders, &a.formEPGURL, &a.formProxyChoice,
				true, &a.formFetchWithHeaders, true, a.addModalBusy)
		})
	}).FillWidth().MaxHeight(maxBodyH)

	ui.Row(c).Justify(ui.End).Shrink(0).Children(func() {
		lbl := tr("保存")
		if a.addModalBusy {
			lbl = tr("正在握手...")
		}
		if action.Button(c.Key("submit-stalker"), lbl, action.ButtonProps{
			Variant: action.Primary,
		}).Disabled(a.addModalBusy).Clicked() {
			a.submitStalkerConfig()
		}
	})
}

func (a *app) submitRemoteConfig() {
	a.submitRemoteConfigWithDetection(true)
}

// submitRemoteConfigAsSubscription imports the current address as a subscription even
// though the smart sniff classified it as a single stream, honoring the user's explicit
// 「继续按订阅添加」 choice (APTV Ch. 4.2). It skips both the preflight and fallback sniffs
// so the result is the list parser's own answer.
func (a *app) submitRemoteConfigAsSubscription() {
	a.setAddLinkProbe(modalLinkProbe{url: strings.TrimSpace(a.formURL)})
	a.submitRemoteConfigWithDetection(false)
}

func (a *app) submitRemoteConfigWithDetection(detect bool) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	rawURL := strings.TrimSpace(a.formURL)
	if !m3u.IsValidHTTPURL(rawURL) {
		a.formError = tr("请输入有效的 http:// 或 https:// 订阅地址")
		return
	}
	// APTV Ch. 14.1 duplicateConfig: adding a second config for the same address asks
	// first, and only an explicit 仍然添加 lets the save through.
	urlKey := configRemoteURLKey(rawURL)
	if !a.consumeDuplicateConfigApproval("remote", urlKey) {
		if dup := a.findDuplicateConfig("remote", urlKey, "", ""); dup != nil {
			a.promptDuplicateConfig("remote", urlKey, dup.DisplayTitle())
			return
		}
	}
	title := strings.TrimSpace(a.formTitle)
	if title == "" {
		det := source.DetectURL(rawURL)
		if det.Title != "" {
			title = det.Title
		} else {
			title = tr("订阅配置")
		}
	}
	draft := &model.Config{
		Title:     title,
		Type:      model.ConfigTypeRemote,
		RemoteURL: rawURL,
	}
	a.applyFormOptionsToConfig(draft, true)
	explicitHeaders := draft.Headers

	client, clientErr := a.httpClientForConfig(draft)
	if clientErr != nil {
		a.formError = clientErr.Error()
		return
	}
	reqCtx := a.baseContext()
	// Both sniff attempts (the pre-import classification and the post-failure fallback) must
	// use the client resolved from this draft's proxy choice, so Smart Add never probes a
	// config's address through another policy or replays that policy's cached outcome. The
	// sniffer is cached by transport policy, not by client pointer; for system-proxy routing
	// one captured snapshot pins both the cache key and the cloned request client, so a proxy
	// change between key creation and the request cannot mix two routes.
	sniffer := a.playlistSnifferForRequest(draft, rawURL, client)

	myGen := a.addModalGen
	seq := a.nextConfigSeq()
	// Resolve every localized string on the UI thread: the dispatch fallbacks may run
	// inline on the worker goroutine in headless builds.
	failurePrefix := tr("链接检测失败：")
	refreshFailurePrefix := tr("拉取订阅失败：")
	a.formError = ""
	a.addModalBusy = true
	reqCfg := a.withEffectiveRequestHeaders(draft)
	sniffHeaders := reqCfg.Headers
	needSniff := detect && isExtensionlessHTTPURL(rawURL)
	if needSniff {
		a.setAddLinkProbe(modalLinkProbe{checking: true, url: rawURL})
	}

	go func() {
		// An extensionless address cannot be classified from its path. Sniff it first so a
		// direct live stream is never imported as an empty subscription, and an HTML login
		// page is reported as such instead of as a cryptic parse failure.
		sniffed := false
		if needSniff {
			out := sniffer.Sniff(reqCtx, rawURL, sniffHeaders, "")
			sniffed = true
			if out.Kind != source.SniffOutcomePlaylist {
				a.dispatchTo(smartAddDispatchScope, func() {
					if a.addModalGen != myGen || !a.addModalOpen {
						return
					}
					a.applyRemoteLinkOutcome(rawURL, out, failurePrefix)
				})
				return
			}
			a.dispatchTo(smartAddDispatchScope, func() {
				if a.addModalGen != myGen || !a.addModalOpen {
					return
				}
				a.setAddLinkProbe(modalLinkProbe{})
			})
		}

		err := source.RefreshConfig(reqCtx, client, reqCfg, nil)
		reqCfg.Headers = explicitHeaders
		var prepared *store.PreparedConfigSave
		if err == nil {
			reqCfg.ID = store.NewID("cfg")
			reqCfg.Seq = seq
			reqCfg.Selected = true
			prepared, err = store.PrepareConfigSaveNormalized(reqCfg)
		}
		// A failed or empty import may actually be a single stream or a login/error page:
		// classify the address once so the form reports what it really serves.
		var fallback source.SniffOutcome
		fallbackSniffed := false
		if detect && !sniffed && (err != nil || prepared == nil || prepared.Config == nil || len(prepared.Config.Channels) == 0) {
			fallback = sniffer.Sniff(reqCtx, rawURL, sniffHeaders, "")
			fallbackSniffed = true
		}
		a.dispatchTo(smartAddDispatchScope, func() {
			if a.addModalGen != myGen || !a.addModalOpen {
				return
			}
			if fallbackSniffed && a.applySniffedLinkOutcome(rawURL, fallback, failurePrefix) {
				a.addModalBusy = false
				return
			}
			if err != nil {
				a.addModalBusy = false
				a.formError = refreshFailurePrefix + err.Error()
				return
			}
			a.rebindPreparedConfigProxy(prepared)
			a.commitPreparedNewConfigAsync(prepared, func(saved *model.Config) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.closeAddConfigModal()
				}
				a.setNotice(fmt.Sprintf(tr("已添加订阅「%s」（%d 个频道）"), saved.DisplayTitle(), saved.ChannelCount), false)
			}, func(saveErr error) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.addModalBusy = false
					a.formError = tr("保存失败：") + saveErr.Error()
				}
			})
		})
	}()
}

func (a *app) submitXtreamConfig() {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	serverURL := strings.TrimSpace(a.formURL)
	user := strings.TrimSpace(a.formUsername)
	pass := strings.TrimSpace(a.formPassword)
	if serverURL == "" || user == "" || pass == "" {
		a.formError = tr("请完整填写服务地址、用户名和密码")
		return
	}
	if !m3u.IsValidHTTPURL(serverURL) {
		a.formError = tr("请输入有效的 http:// 或 https:// 服务地址")
		return
	}
	urlKey := configRemoteURLKey(serverURL)
	fingerprint := urlKey + "\x00" + strings.ToLower(user)
	if !a.consumeDuplicateConfigApproval("xtream", fingerprint) {
		if dup := a.findDuplicateConfig("xtream", urlKey, user, ""); dup != nil {
			a.promptDuplicateConfig("xtream", fingerprint, dup.DisplayTitle())
			return
		}
	}
	title := strings.TrimSpace(a.formTitle)
	if title == "" {
		title = "Xtream - " + user
	}
	draft := &model.Config{
		Title:     title,
		Type:      model.ConfigTypeXtream,
		RemoteURL: serverURL,
		Username:  user,
		Password:  pass,
	}
	a.applyFormOptionsToConfig(draft, true)
	explicitHeaders := draft.Headers

	client, clientErr := a.httpClientForConfig(draft)
	if clientErr != nil {
		a.formError = clientErr.Error()
		return
	}
	reqCtx := a.baseContext()

	myGen := a.addModalGen
	seq := a.nextConfigSeq()
	a.formError = ""
	a.addModalBusy = true
	reqCfg := a.withEffectiveRequestHeaders(draft)

	go func() {
		err := source.RefreshConfig(reqCtx, client, reqCfg, nil)
		reqCfg.Headers = explicitHeaders
		var prepared *store.PreparedConfigSave
		if err == nil {
			reqCfg.ID = store.NewID("cfg")
			reqCfg.Seq = seq
			reqCfg.Selected = true
			prepared, err = store.PrepareConfigSaveNormalized(reqCfg)
		}
		a.dispatch(func() {
			if a.addModalGen != myGen || !a.addModalOpen {
				return
			}
			if err != nil {
				a.addModalBusy = false
				a.formError = tr("Xtream 导入失败：") + err.Error()
				return
			}
			a.rebindPreparedConfigProxy(prepared)
			a.commitPreparedNewConfigAsync(prepared, func(saved *model.Config) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.closeAddConfigModal()
				}
				a.setNotice(fmt.Sprintf(tr("已导入 Xtream「%s」（%d 个频道）"), saved.DisplayTitle(), saved.ChannelCount), false)
			}, func(saveErr error) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.addModalBusy = false
					a.formError = tr("保存失败：") + saveErr.Error()
				}
			})
		})
	}()
}

func (a *app) submitStalkerConfig() {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	portalURL := strings.TrimSpace(a.formURL)
	mac := strings.TrimSpace(a.formMAC)
	if portalURL == "" || mac == "" {
		a.formError = tr("请填写 Portal 地址和 MAC 地址")
		return
	}
	if !m3u.IsValidHTTPURL(portalURL) {
		a.formError = tr("请输入有效的 http:// 或 https:// Portal 地址")
		return
	}
	urlKey := configRemoteURLKey(portalURL)
	fingerprint := urlKey + "\x00" + normalizeStalkerMAC(mac)
	if !a.consumeDuplicateConfigApproval("stalker", fingerprint) {
		if dup := a.findDuplicateConfig("stalker", urlKey, "", mac); dup != nil {
			a.promptDuplicateConfig("stalker", fingerprint, dup.DisplayTitle())
			return
		}
	}
	title := strings.TrimSpace(a.formTitle)
	if title == "" {
		title = "Stalker"
	}
	draft := &model.Config{
		Title:     title,
		Type:      model.ConfigTypeStalker,
		RemoteURL: portalURL,
		Password:  mac,
		NoPreview: true,
	}
	a.applyFormOptionsToConfig(draft, true)
	explicitHeaders := draft.Headers

	client, clientErr := a.httpClientForConfig(draft)
	if clientErr != nil {
		a.formError = clientErr.Error()
		return
	}
	reqCtx := a.baseContext()

	myGen := a.addModalGen
	seq := a.nextConfigSeq()
	a.formError = ""
	a.addModalBusy = true
	reqCfg := a.withEffectiveRequestHeaders(draft)

	go func() {
		err := source.RefreshConfig(reqCtx, client, reqCfg, nil)
		reqCfg.Headers = explicitHeaders
		var prepared *store.PreparedConfigSave
		if err == nil {
			reqCfg.ID = store.NewID("cfg")
			reqCfg.Seq = seq
			reqCfg.Selected = true
			prepared, err = store.PrepareConfigSaveNormalized(reqCfg)
		}
		a.dispatch(func() {
			if a.addModalGen != myGen || !a.addModalOpen {
				return
			}
			if err != nil {
				a.addModalBusy = false
				a.formError = tr("Stalker 导入失败：") + err.Error()
				return
			}
			a.rebindPreparedConfigProxy(prepared)
			a.commitPreparedNewConfigAsync(prepared, func(saved *model.Config) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.closeAddConfigModal()
				}
				a.setNotice(fmt.Sprintf(tr("已导入 Stalker「%s」（%d 个频道）"), saved.DisplayTitle(), saved.ChannelCount), false)
			}, func(saveErr error) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.addModalBusy = false
					a.formError = tr("保存失败：") + saveErr.Error()
				}
			})
		})
	}()
}

func (a *app) renderEditConfigFormBody(c *ui.Context, maxBodyH float32) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	tk := lobeTokens(c)
	winW, _ := c.Size()
	canRefresh := a.editCfgType == model.ConfigTypeRemote || a.editCfgType == model.ConfigTypeXtream || a.editCfgType == model.ConfigTypeStalker || a.editCfgType == model.ConfigTypeMerge
	lobeModalHeader(c, tr("修改配置"), false, "edit-cfg-close", tr("取消"), func() {
		a.closeEditConfigModal()
	})

	layout.ScrollArea(c.Key("ecfg-scroll"), layout.ScrollAreaProps{}, func() {
		ui.Column(c).FillWidth().Gap(12).Padding(0, 4, 4, 0).Children(func() {
			configFormColumns(c, winW, func() {
				ui.Field(c.Key("f-ecfg-title"), tr("配置名称 *"), func() {
					clearOnChange(lobeInput(c.Key("ecfg-title"), &a.editCfgTitle, "", false, a.editCfgError != ""), &a.editCfgError)
				}).Error(a.editCfgError)

				switch a.editCfgType {
				case model.ConfigTypeRemote:
					ui.Field(c.Key("f-ecfg-url"), tr("订阅地址 *"), func() {
						clearOnChange(lobeInput(c.Key("ecfg-url"), &a.editCfgURL, "", false, false), &a.editCfgError)
					})
				case model.ConfigTypeXtream:
					ui.Field(c.Key("f-ecfg-xurl"), tr("服务地址 *"), func() {
						clearOnChange(lobeInput(c.Key("ecfg-xurl"), &a.editCfgURL, "", false, false), &a.editCfgError)
					})
					configFormFieldRow(c, winW, func() {
						ui.Field(c.Key("f-ecfg-user"), tr("用户名 *"), func() {
							clearOnChange(lobeInput(c.Key("ecfg-user"), &a.editCfgUsername, "", false, false), &a.editCfgError)
						})
					}, func() {
						ui.Field(c.Key("f-ecfg-pass"), tr("密码 *"), func() {
							clearOnChange(lobePasswordInput(c.Key("ecfg-pass"), &a.editCfgPassword, "", false, false), &a.editCfgError)
						})
					})
				case model.ConfigTypeStalker:
					ui.Field(c.Key("f-ecfg-surl"), tr("Portal 地址 *"), func() {
						clearOnChange(lobeInput(c.Key("ecfg-surl"), &a.editCfgURL, "", false, false), &a.editCfgError)
					})
					ui.Field(c.Key("f-ecfg-mac"), tr("MAC 地址 *"), func() {
						clearOnChange(lobeInput(c.Key("ecfg-mac"), &a.editCfgPassword, "", false, false), &a.editCfgError)
					})
				case model.ConfigTypeMerge:
					ui.Field(c.Key("f-ecfg-merge-src"), tr("聚合成员（按顺序优先）"), func() {
						ui.Column(c).FillWidth().Gap(6).Children(func() {
							field.SearchBar(c.Key("ecfg-merge-search"), &a.mergeSearchQuery, field.SearchBarProps{
								Placeholder: tr("搜索来源配置"),
								Variant:     field.InputOutlined,
								Size:        theme.Small,
							}).Label(tr("搜索来源配置"))
							layout.Block(c, layout.BlockProps{
								Variant: layout.BlockFilled,
							}).FillWidth().Radius(tk.BorderRadius).Clip().Children(func() {
								layout.ScrollArea(c.Key("ecfg-merge-scroll"), layout.ScrollAreaProps{}, func() {
									ui.Column(c).FillWidth().Padding(8, 10).Gap(6).Children(func() {
										q := strings.TrimSpace(strings.ToLower(a.mergeSearchQuery))
										count := 0
										for _, cfg := range a.configs {
											if cfg.ID == a.editCfgID || cfg.Archive || cfg.Type == model.ConfigTypeMerge {
												continue
											}
											if q != "" && !strings.Contains(strings.ToLower(cfg.DisplayTitle()), q) {
												continue
											}
											count++
											idx := slices.Index(a.editCfgMergeSelectedIDs, cfg.ID)
											checked := idx >= 0
											label := fmt.Sprintf(tr("%s（%d 频道）"), cfg.DisplayTitle(), cfg.ChannelCount)
											if checked {
												label = fmt.Sprintf("[%d] %s", idx+1, label)
											}
											ui.Row(c.Key("ecfg-mrow-" + cfg.ID)).FillWidth().AlignItems(ui.Center).Gap(4).Children(func() {
												// The label column truncates instead of pushing the reorder
												// buttons past the modal's right edge.
												ui.Column(c).Grow(1).MinWidth(0).Clip().Children(func() {
													cb := choice.Checkbox(c.Key("ecfg-mcb-"+cfg.ID), &checked, label, choice.CheckboxProps{})
													if cb.Changed() {
														if checked {
															a.editCfgMergeSelectedIDs = append(a.editCfgMergeSelectedIDs, cfg.ID)
														} else {
															a.editCfgMergeSelectedIDs = slices.DeleteFunc(a.editCfgMergeSelectedIDs, func(id string) bool { return id == cfg.ID })
														}
													}
												})
												if checked && len(a.editCfgMergeSelectedIDs) > 1 {
													if action.Button(c.Key("ecfg-mup-"+cfg.ID), "↑", action.ButtonProps{
														Variant: action.Text,
														Size:    theme.Small,
													}).Disabled(idx <= 0).Clicked() {
														a.editCfgMergeSelectedIDs[idx-1], a.editCfgMergeSelectedIDs[idx] = a.editCfgMergeSelectedIDs[idx], a.editCfgMergeSelectedIDs[idx-1]
													}
													if action.Button(c.Key("ecfg-mdn-"+cfg.ID), "↓", action.ButtonProps{
														Variant: action.Text,
														Size:    theme.Small,
													}).Disabled(idx >= len(a.editCfgMergeSelectedIDs)-1).Clicked() {
														a.editCfgMergeSelectedIDs[idx+1], a.editCfgMergeSelectedIDs[idx] = a.editCfgMergeSelectedIDs[idx], a.editCfgMergeSelectedIDs[idx+1]
													}
												}
											})
										}
										if count == 0 {
											ui.Text(c, tr("暂无可聚合的非归档配置")).FontSize(12).TextColor(tk.TextDescription)
										}
									})
								}).FillWidth().Height(150)
							})
						})
					})
				}
			}, func() {
				ui.Column(c).FillWidth().Children(func() {
					isStalker := a.editCfgType == model.ConfigTypeStalker
					a.renderConfigDisplaySwitches(c, "ecfg", canRefresh, &a.editCfgAutoRefresh, &a.editCfgRefreshMins,
						!isStalker, &a.editCfgNoPreview, &a.editCfgAutoRefreshPreview, !isStalker, &a.editCfgHideDelay,
						&a.editCfgHideBuiltinLogo, &a.editCfgHideGroup, false)
				})
			})

			a.renderConfigAdvancedSection(c, "ecfg", &a.editCfgAdvancedOpen,
				&a.editCfgUA, &a.editCfgReferer, &a.editCfgHeaders, &a.editCfgEPGURL, &a.editCfgProxyID,
				a.editCfgType != model.ConfigTypeMerge, &a.editCfgFetchWithHeaders,
				a.editCfgType != model.ConfigTypeMerge, false)
		})
	}).FillWidth().MaxHeight(maxBodyH)

	ui.Row(c).Justify(ui.End).Gap(8).Shrink(0).Margin(2, 0, 0, 0).Children(func() {
		if canRefresh {
			if action.Button(c.Key("edit-cfg-save"), tr("保存修改"), action.ButtonProps{
				Variant: action.Default,
			}).Clicked() {
				a.saveEditedConfigWithRefresh(false)
			}
			if action.Button(c.Key("edit-cfg-save-refresh"), tr("保存并刷新"), action.ButtonProps{
				Variant: action.Primary,
			}).Disabled(a.busyMessage != "").Clicked() {
				a.saveEditedConfigWithRefresh(true)
			}
		} else {
			if action.Button(c.Key("edit-cfg-save"), tr("保存修改"), action.ButtonProps{
				Variant: action.Primary,
			}).Clicked() {
				a.saveEditedConfigWithRefresh(false)
			}
		}
	})
}

func (a *app) renderEditConfigModal(c *ui.Context) {
	if a.hasConfigFormWindow() {
		return
	}
	winW, winH := c.Size()
	modalW := float32(660)
	if winW > 0 && winW-64 < modalW {
		modalW = max(460, winW-64)
	}
	maxBodyH := float32(430)
	if winH > 0 && winH-160 < maxBodyH {
		maxBodyH = max(210, winH-160)
	}

	lobeModalKeyed(c, "modal-edit-cfg", &a.editCfgModalOpen, func() {
		c.OnWindowShortcut(ui.Cmd, ui.KeyEnter, a.submitConfigForm)
		ui.Column(c).Width(modalW).Gap(12).Children(func() {
			a.renderEditConfigFormBody(c, maxBodyH)
		})
	})
}

func (a *app) saveEditedConfig() {
	a.saveEditedConfigWithRefresh(false)
}

func (a *app) saveEditedConfigWithRefresh(andRefresh bool) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	cur := a.findConfigByID(a.editCfgID)
	if cur == nil {
		a.editCfgError = tr("目标配置不存在或已被删除")
		return
	}
	title := strings.TrimSpace(a.editCfgTitle)
	if title == "" {
		a.editCfgError = tr("配置名称不能为空")
		return
	}
	epgURL := strings.TrimSpace(a.editCfgEPGURL)
	if epgURL != "" && !m3u.IsValidHTTPURL(epgURL) {
		a.editCfgError = tr("专属 EPG 地址必须为有效的 http:// 或 https:// 地址")
		return
	}
	// Prepare metadata-only copy with cloned MetaData so editing never mutates shared maps or channels_json.
	meta := *cur
	if cur.MetaData != nil {
		meta.MetaData = make(map[string]string, len(cur.MetaData))
		for k, v := range cur.MetaData {
			meta.MetaData[k] = v
		}
	}
	meta.Title = title
	meta.EPGURL = epgURL
	if a.editCfgProxyID == proxyChoiceDirect {
		meta.ProxyID = ""
		meta.SetDirectProxy(true)
	} else {
		// The bound named proxy may have been deleted in Settings while this edit form
		// stayed open: never resurrect a dangling ProxyID, fall back to the global proxy.
		meta.ProxyID = a.resolveNamedProxyChoice(a.editCfgProxyID)
		meta.SetDirectProxy(false)
	}
	meta.RefreshInterval = int(a.editCfgRefreshMins)
	if meta.RefreshInterval <= 0 {
		meta.RefreshInterval = model.DefaultRefreshIntervalMinutes
	}
	switch meta.Type {
	case model.ConfigTypeRemote, model.ConfigTypeXtream, model.ConfigTypeStalker, model.ConfigTypeMerge:
		meta.AutoRefresh = a.editCfgAutoRefresh
	}
	meta.NoPreview = a.editCfgNoPreview || meta.Type == model.ConfigTypeStalker
	meta.AutoRefreshPreview = !meta.NoPreview && a.editCfgAutoRefreshPreview
	meta.HideDelay = a.editCfgHideDelay
	meta.SetHideBuiltinLogo(a.editCfgHideBuiltinLogo)
	meta.SetHideGroup(a.editCfgHideGroup)
	meta.SetFetchWithHeaders(a.editCfgFetchWithHeaders)
	meta.Headers = combineStandardHeaders(a.editCfgUA, a.editCfgReferer, a.editCfgHeaders)

	stalkerConnectionChanged := false
	switch meta.Type {
	case model.ConfigTypeRemote:
		u := strings.TrimSpace(a.editCfgURL)
		if !m3u.IsValidHTTPURL(u) {
			a.editCfgError = tr("订阅地址必须为有效的 http:// 或 https:// 地址")
			return
		}
		meta.RemoteURL = u
	case model.ConfigTypeXtream:
		u := strings.TrimSpace(a.editCfgURL)
		user := strings.TrimSpace(a.editCfgUsername)
		pass := strings.TrimSpace(a.editCfgPassword)
		if u == "" || user == "" || pass == "" {
			a.editCfgError = tr("请完整填写服务地址、用户名和密码")
			return
		}
		if !m3u.IsValidHTTPURL(u) {
			a.editCfgError = tr("服务地址必须为有效的 http:// 或 https:// 地址")
			return
		}
		meta.RemoteURL = u
		meta.Username = user
		meta.Password = pass
	case model.ConfigTypeStalker:
		u := strings.TrimSpace(a.editCfgURL)
		mac := strings.TrimSpace(a.editCfgPassword)
		if u == "" || mac == "" {
			a.editCfgError = tr("请填写 Portal 地址和 MAC 地址")
			return
		}
		if !m3u.IsValidHTTPURL(u) {
			a.editCfgError = tr("Portal 地址必须为有效的 http:// 或 https:// 地址")
			return
		}
		// Clear cached Stalker endpoint & token whenever portal URL or MAC changes so the new MAC
		// is never sent to the previous portal (Round 17 P1-3).
		stalkerConnectionChanged = u != cur.RemoteURL || mac != cur.Password
		if stalkerConnectionChanged {
			delete(meta.MetaData, "endpoint")
			delete(meta.MetaData, "token")
		}
		meta.RemoteURL = u
		meta.Password = mac
	case model.ConfigTypeMerge:
		var validIDs []string
		for _, id := range a.editCfgMergeSelectedIDs {
			src := a.findConfigByID(id)
			if src != nil && !src.Archive && src.ID != cur.ID && src.Type != model.ConfigTypeMerge {
				validIDs = append(validIDs, id)
			}
		}
		if len(validIDs) == 0 {
			a.editCfgError = tr("请至少选择一个有效的来源配置")
			return
		}
		meta.MergeSourceIDs = validIDs
	}

	mergeMembersChanged := meta.Type == model.ConfigTypeMerge && !slices.Equal(cur.MergeSourceIDs, meta.MergeSourceIDs)
	if mergeMembersChanged {
		rebuilt := cloneConfig(cur)
		applyConfigMetadata(rebuilt, &meta, cur.Rev)
		memberSources := a.configs
		var expectedDeps map[string]store.ExpectedDepState
		if a.store != nil {
			// Load fresh member rows from SQLite and verify their revisions atomically via CASWithDeps
			// so a pending UI refresh callback cannot cause stale member channels to be persisted (Round 17 P2-8).
			freshMembers := make([]*model.Config, 0, len(meta.MergeSourceIDs))
			expectedDeps = make(map[string]store.ExpectedDepState, len(meta.MergeSourceIDs))
			for _, id := range meta.MergeSourceIDs {
				fresh, getErr := a.store.GetConfig(id)
				if getErr != nil || fresh.Archive || fresh.Type == model.ConfigTypeMerge {
					a.editCfgError = tr("部分来源配置已被删除或归档，请重新选择")
					return
				}
				fresh.NormalizeDefaults()
				freshMembers = append(freshMembers, fresh)
				expectedDeps[id] = store.ExpectedDepState{Exists: true, Archive: fresh.Archive, Rev: fresh.Rev}
				if mem := a.findConfigByID(id); mem != nil && mem.Rev < fresh.Rev {
					freshCopy := *fresh
					freshCopy.Selected = mem.Selected
					freshCopy.Seq = mem.Seq
					*mem = freshCopy
					a.bumpConfigRev(id)
				}
			}
			memberSources = freshMembers
		}
		if err := source.RefreshConfig(a.baseContext(), nil, rebuilt, memberSources); err != nil {
			a.editCfgError = tr("重新聚合失败：") + err.Error()
			return
		}
		if a.store != nil {
			prep, prepErr := store.PrepareConfigSaveNormalized(rebuilt)
			if prepErr != nil {
				a.editCfgError = tr("保存失败：") + prepErr.Error()
				return
			}
			newRev, err := a.store.SavePreparedConfigCASWithDeps(prep, cur.Rev, expectedDeps)
			if err != nil {
				a.editCfgError = tr("保存失败：") + err.Error()
				return
			}
			rebuilt.Rev = newRev
		}
		rebuilt.Selected = cur.Selected
		rebuilt.Seq = cur.Seq
		*cur = *rebuilt
		a.bumpConfigRev(cur.ID)
		a.closeEditConfigModal()
		a.setNotice(tr("已更新聚合配置「")+cur.DisplayTitle()+"」", false)
		return
	}

	if stalkerConnectionChanged {
		if err := a.saveEditedStalkerConnection(cur, &meta); err != nil {
			if errors.Is(err, store.ErrConfigConflict) {
				a.reloadAfterEditConfigConflict()
				return
			}
			a.editCfgError = tr("保存失败：") + err.Error()
			return
		}
	} else if a.store != nil {
		var newRev int64
		var err error
		if origin, ok := a.editConfigOrigin(); ok {
			newRev, err = a.store.UpdateConfigMetadataChecked(&meta, &origin)
		} else {
			newRev, err = a.store.UpdateConfigMetadata(&meta)
		}
		if err != nil {
			if errors.Is(err, store.ErrConfigConflict) {
				// A restore (or another edit) changed this config's metadata while the form was
				// open. Never write the stale form over it: reload what is stored, refresh the
				// CAS baseline, and let the user decide what to save next.
				a.reloadAfterEditConfigConflict()
				return
			}
			a.editCfgError = tr("保存失败：") + err.Error()
			return
		}
		if newRev != cur.Rev+1 {
			if fresh, getErr := a.store.GetConfig(cur.ID); getErr == nil {
				fresh.NormalizeDefaults()
				fresh.Selected = cur.Selected
				*cur = *fresh
				a.markConfigChannelsLoaded(cur.ID)
			} else {
				applyConfigMetadata(cur, &meta, newRev)
				// The full row could not be reread, so cur.Channels may predate the
				// background write that advanced the revision. Keeping them while
				// advancing Rev would let a later channel edit pass CAS with stale
				// channels and overwrite that intervening update: drop them and force
				// the next channel access to reload the authoritative row.
				cur.Channels = nil
				delete(a.channelsLoaded, cur.ID)
			}
		} else {
			applyConfigMetadata(cur, &meta, newRev)
		}
	} else {
		applyConfigMetadata(cur, &meta, cur.Rev)
	}
	a.bumpConfigRev(cur.ID)
	a.closeEditConfigModal()
	a.setNotice(tr("已更新配置「")+cur.DisplayTitle()+"」", false)
	if andRefresh && isConfigRefreshable(cur) {
		a.refreshConfigAsync(cur)
	}
}

// reloadAfterEditConfigConflict reports the localized conflict notice for a save whose form
// metadata no longer matches what is stored, reloads the persisted state, and re-bases the
// still-open form on the fresh row so the user's next save is meaningful.
func (a *app) reloadAfterEditConfigConflict() {
	a.editCfgError = i18n.T(a.settings.language, "配置已被其他操作修改，已重新载入最新内容，请确认后重试")
	a.reloadFromStore()
	if fresh := a.findConfigByID(a.editCfgID); fresh != nil {
		a.setEditConfigOrigin(fresh)
	}
}

// configMetadataMatchesEditBaseline reports whether stored still holds either the metadata the
// Edit Config form loaded (origin) or the metadata the form is about to write, column by
// column, mirroring store.UpdateConfigMetadataChecked. The full-row Stalker connection save
// CASes only on rev, so without this check a retry after a channel refresh would re-apply the
// stale form's metadata over a title (or any other metadata column) a restore changed while the
// modal was open. The Stalker endpoint/token cache is ignored: a background refresh rewrites it
// on its own, and a connection edit deletes it anyway.
func configMetadataMatchesEditBaseline(stored, origin, write *model.Config) bool {
	if stored == nil || origin == nil || write == nil {
		return false
	}
	strEq := func(s, o, w string) bool { return s == o || s == w }
	if !strEq(stored.DisplayTitle(), origin.DisplayTitle(), write.DisplayTitle()) ||
		!strEq(stored.RemoteURL, origin.RemoteURL, write.RemoteURL) ||
		!strEq(stored.Username, origin.Username, write.Username) ||
		!strEq(stored.Password, origin.Password, write.Password) ||
		!strEq(stored.EPGURL, origin.EPGURL, write.EPGURL) ||
		!strEq(strings.TrimSpace(stored.ProxyID), strings.TrimSpace(origin.ProxyID), strings.TrimSpace(write.ProxyID)) {
		return false
	}
	if stored.RefreshInterval != origin.RefreshInterval && stored.RefreshInterval != write.RefreshInterval {
		return false
	}
	if stored.AutoRefresh != origin.AutoRefresh && stored.AutoRefresh != write.AutoRefresh {
		return false
	}
	if stored.AutoRefreshPreview != origin.AutoRefreshPreview && stored.AutoRefreshPreview != write.AutoRefreshPreview {
		return false
	}
	if stored.NoPreview != origin.NoPreview && stored.NoPreview != write.NoPreview {
		return false
	}
	if stored.HideDelay != origin.HideDelay && stored.HideDelay != write.HideDelay {
		return false
	}
	if !maps.Equal(stored.Headers, origin.Headers) && !maps.Equal(stored.Headers, write.Headers) {
		return false
	}
	storedMeta := configMetadataWithoutStalkerSession(stored.MetaData)
	if !maps.Equal(storedMeta, configMetadataWithoutStalkerSession(origin.MetaData)) &&
		!maps.Equal(storedMeta, configMetadataWithoutStalkerSession(write.MetaData)) {
		return false
	}
	return slices.Equal(stored.MergeSourceIDs, origin.MergeSourceIDs) ||
		slices.Equal(stored.MergeSourceIDs, write.MergeSourceIDs)
}

// configMetadataWithoutStalkerSession copies meta without the portal endpoint/token cache that a
// background Stalker refresh rewrites independently of any user edit.
func configMetadataWithoutStalkerSession(meta map[string]string) map[string]string {
	out := make(map[string]string, len(meta))
	for k, v := range meta {
		if k == "endpoint" || k == "token" {
			continue
		}
		out[k] = v
	}
	return out
}

func (a *app) saveEditedStalkerConnection(cur, meta *model.Config) error {
	base := cur
	origin, hasOrigin := a.editConfigOrigin()
	// A cold-start config is a metadata-only summary: its in-memory channel slice is empty
	// even though channels_json in SQLite is not, and its summary rev already matches the
	// stored row. Cloning it would persist an empty channel list, and because the rev still
	// matches, the CAS conflict that would reload the full row never fires. Load the
	// persisted row before the first attempt (and on every retry), and abort visibly when it
	// cannot be read rather than overwrite saved channels with an empty list.
	loadBase := func() error {
		if a.store == nil {
			return nil
		}
		fresh, err := a.store.GetConfig(cur.ID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return store.ErrConfigConflict
			}
			return fmt.Errorf("%s：%w", i18n.T(a.settings.language, "读取配置失败"), err)
		}
		fresh.NormalizeDefaults()
		fresh.Selected = cur.Selected
		base = fresh
		return nil
	}
	if err := loadBase(); err != nil {
		return err
	}
	// Save the channel identities and connection metadata in the same revision.
	// Retry with the current channel list if a refresh commits before this edit, but only while
	// the stored metadata still matches the form's baseline (or the values this form writes):
	// a retry must never re-apply stale form metadata over a restore or another edit.
	for attempt := range 4 {
		if attempt > 0 {
			if err := loadBase(); err != nil {
				return err
			}
		}
		if hasOrigin && !configMetadataMatchesEditBaseline(base, &origin, meta) {
			return store.ErrConfigConflict
		}
		cp := cloneConfig(base)
		applyConfigMetadata(cp, meta, base.Rev)
		for _, ch := range cp.Channels {
			if strings.TrimSpace(ch[model.KeyStalkerCmd]) == "" {
				continue
			}
			ch[model.KeyStalkerPortal] = cp.RemoteURL
			ch[model.KeyStalkerMAC] = cp.Password
			delete(ch, model.KeyStalkerEndpt)
			ch.RecomputeKey()
		}
		if a.store != nil {
			prep, err := store.PrepareConfigSaveNormalized(cp)
			if err != nil {
				return err
			}
			if _, err := a.store.SavePreparedConfigCAS(prep, base.Rev); err != nil {
				if errors.Is(err, store.ErrConfigConflict) {
					continue
				}
				return err
			}
		}
		cp.Selected = cur.Selected
		*cur = *cp
		a.markConfigChannelsLoaded(cur.ID)
		return nil
	}
	return store.ErrConfigConflict
}

func applyConfigMetadata(dst, src *model.Config, newRev int64) {
	dst.Title = src.Title
	dst.EPGURL = src.EPGURL
	dst.RefreshInterval = src.RefreshInterval
	dst.AutoRefresh = src.AutoRefresh
	dst.AutoRefreshPreview = src.AutoRefreshPreview
	dst.NoPreview = src.NoPreview
	dst.HideDelay = src.HideDelay
	dst.RemoteURL = src.RemoteURL
	dst.Headers = src.Headers
	dst.MetaData = src.MetaData
	dst.Username = src.Username
	dst.Password = src.Password
	dst.ProxyID = src.ProxyID
	dst.MergeSourceIDs = slices.Clone(src.MergeSourceIDs)
	dst.UpdatedAt = src.UpdatedAt
	dst.Rev = newRev
}

func catchupModeSelectOptions(language, current string) []field.SelectOption {
	opts := []field.SelectOption{
		{Value: "", Label: i18n.T(language, "默认")},
		{Value: "default", Label: "default"},
		{Value: "append", Label: "append"},
		{Value: "shift", Label: "shift"},
		{Value: "flussonic", Label: "flussonic"},
	}
	cur := strings.TrimSpace(current)
	if cur != "" {
		found := false
		for _, o := range opts {
			if o.Value == cur {
				found = true
				break
			}
		}
		if !found {
			opts = append(opts, field.SelectOption{Value: cur, Label: cur})
		}
	}
	return opts
}

func (a *app) renderAddChannelModal(c *ui.Context) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	tk := lobeTokens(c)
	winW, winH := c.Size()
	modalW := float32(520)
	if winW > 0 {
		modalW = min(modalW, max(float32(320), winW-48))
	}
	maxBodyH := float32(310)
	if winH > 0 {
		maxBodyH = min(maxBodyH, max(float32(150), winH-210))
	}
	m := lobeModalKeyed(c, "modal-add-ch", &a.channelModalOpen, func() {
		c.OnWindowShortcut(ui.Cmd, ui.KeyEnter, a.submitChannelModalForm)
		ui.Column(c).Width(modalW).Gap(12).Children(func() {
			lobeModalHeader(c, tr("添加频道"), a.channelModalBusy, "add-ch-close", tr("关闭"), func() {
				a.closeAddChannelModal()
			})

			prevTab := a.channelModalTab
			action.Segmented(c.Key("add-ch-seg"), &a.channelModalTab, []string{tr("单个频道"), tr("多个频道"), tr("融合频道"), tr("从收藏添加")}, action.SegmentedProps{
				Variant: action.SegmentedFilled,
				Size:    theme.Small,
				Block:   true,
			}).Disabled(a.channelModalBusy)
			if a.channelModalTab != prevTab {
				if a.channelModalBusy {
					a.channelModalTab = prevTab
				} else {
					a.channelFormError = ""
				}
			}

			switch a.channelModalTab {
			case 0:
				layout.ScrollArea(c.Key("add-ch-scroll"), layout.ScrollAreaProps{}, func() {
					ui.Column(c).FillWidth().Gap(10).Padding(0, 4, 4, 0).Children(func() {
						ui.Field(c.Key("f-ch-url"), tr("频道链接 *"), func() {
							in := lobeInput(c.Key("ch-url"), &a.chFormURL, "http:// / rtsp:// / rtmp:// / rtp://", false, a.channelFormError != "")
							clearOnChange(in, &a.channelFormError)
							if in.Submitted() {
								a.submitSingleChannel()
							}
						}).Error(a.channelFormError)
						ui.Row(c).Gap(10).FillWidth().Children(func() {
							ui.Field(c.Key("f-ch-name"), tr("频道名称"), func() {
								lobeInput(c.Key("ch-name"), &a.chFormName, tr("例如：CCTV-1"), false, false)
							}).Grow(1)
							ui.Field(c.Key("f-ch-group"), tr("分组名称"), func() {
								lobeInput(c.Key("ch-group"), &a.chFormGroup, tr("留空归入「未分类」"), false, false)
							}).Grow(1)
						})
						ui.Row(c).Gap(10).FillWidth().Children(func() {
							ui.Field(c.Key("f-ch-tvgid"), "EPG ID (tvg-id)", func() {
								lobeInput(c.Key("ch-tvgid"), &a.chFormTvgID, tr("可选"), false, false)
							}).Grow(1)
							ui.Field(c.Key("f-ch-tvgname"), tr("EPG 名称 (tvg-name)"), func() {
								lobeInput(c.Key("ch-tvgname"), &a.chFormTvgName, tr("可选"), false, false)
							}).Grow(1)
						})
						ui.Field(c.Key("f-ch-logo"), tr("台标链接 (tvg-logo)"), func() {
							ui.Row(c).FillWidth().AlignItems(ui.End).Gap(8).Children(func() {
								ui.Column(c).Grow(1).MinWidth(0).Children(func() {
									lobeInput(c.Key("ch-logo"), &a.chFormLogo, tr("https://...（可选）"), false, false)
								})
								a.renderChannelLogoImportButton(c)
							})
						})
						ui.Row(c).Gap(10).FillWidth().Children(func() {
							ui.Field(c.Key("f-ch-ua"), "User-Agent", func() {
								lobeInput(c.Key("ch-ua"), &a.chFormUA, tr("可选"), false, false)
							}).Grow(1)
							ui.Field(c.Key("f-ch-ref"), "Referer", func() {
								lobeInput(c.Key("ch-ref"), &a.chFormReferer, tr("可选"), false, false)
							}).Grow(1)
						})
						ui.Field(c.Key("f-ch-headers"), tr("自定义请求头 (每行 Key: Value)"), func() {
							lobeTextArea(c.Key("ch-headers"), &a.chFormHeaders, tr("每行一条 Key: Value"), 2, 4, false, false)
						})
						ui.Row(c).Gap(10).FillWidth().Children(func() {
							ui.Field(c.Key("f-ch-catchup-mode"), tr("回看模式 (catchup)"), func() {
								lobeSelectOptions(c.Key("ch-catchup-mode"), &a.chFormCatchup, catchupModeSelectOptions(a.settings.language, a.chFormCatchup), 0, false)
							}).Width(150)
							ui.Field(c.Key("f-ch-catchup"), tr("回看地址模板 (catchup-source)"), func() {
								lobeInput(c.Key("ch-catchup"), &a.chFormCatchupSource, tr("可选"), false, false)
							}).Grow(1)
						})
						ui.Row(c).Gap(10).FillWidth().Children(func() {
							ui.Field(c.Key("f-ch-hproxy"), tr("HTTP 代理"), func() {
								lobeInput(c.Key("ch-hproxy"), &a.chFormHTTPProxy, tr("host:port（可选）"), false, false)
							}).Grow(1)
							ui.Field(c.Key("f-ch-s5proxy"), tr("SOCKS5 代理"), func() {
								lobeInput(c.Key("ch-s5proxy"), &a.chFormSOCKS5Proxy, tr("host:port（可选）"), false, false)
							}).Grow(1)
						})
					})
				}).FillWidth().MaxHeight(maxBodyH)

				ui.Row(c).Justify(ui.End).Shrink(0).Margin(2, 0, 0, 0).Children(func() {
					if action.Button(c.Key("submit-single-ch"), tr("保存频道"), action.ButtonProps{
						Variant: action.Primary,
					}).Clicked() {
						a.submitSingleChannel()
					}
				})

			case 1:
				// The paste area scrolls inside a bounded region so the 批量添加 footer
				// never clips off-screen in a 720x480 window.
				layout.ScrollArea(c.Key("add-batch-scroll"), layout.ScrollAreaProps{}, func() {
					ui.Column(c).FillWidth().Padding(0, 4, 4, 0).Children(func() {
						ui.Field(c.Key("f-ch-batch"), tr("M3U / TXT 频道内容"), func() {
							in := lobeTextArea(c.Key("ch-batch"), &a.chFormBatchText, "CCTV-1,http://...\nCCTV-2,http://...", 8, 12, a.channelModalBusy, a.channelFormError != "")
							clearOnChange(in, &a.channelFormError)
						}).Error(a.channelFormError)
					})
				}).FillWidth().MaxHeight(maxBodyH)

				ui.Row(c).Justify(ui.End).Shrink(0).Margin(4, 0, 0, 0).Children(func() {
					lbl := tr("批量添加")
					if a.channelModalBusy {
						lbl = tr("正在解析...")
					}
					if action.Button(c.Key("submit-batch-ch"), lbl, action.ButtonProps{
						Variant: action.Primary,
					}).Disabled(a.channelModalBusy).Clicked() {
						a.submitBatchChannelsAsync()
					}
				})

			case 2:
				// Fusion Channel Creator (APTV 27-add-fusion-top.png): video + audio streams with A/V offsets.
				layout.ScrollArea(c.Key("add-fusion-scroll"), layout.ScrollAreaProps{}, func() {
					ui.Column(c).FillWidth().Gap(10).Padding(0, 4, 4, 0).Children(func() {
						ui.Row(c).Gap(10).FillWidth().Children(func() {
							ui.Field(c.Key("f-fus-name"), tr("频道名称 *"), func() {
								lobeInput(c.Key("fus-name"), &a.chFormName, tr("例如：CCTV-1 融合流"), false, false)
							}).Grow(1)
							ui.Field(c.Key("f-fus-grp"), tr("分组名称"), func() {
								lobeInput(c.Key("fus-grp"), &a.chFormGroup, tr("留空归入「未分类」"), false, false)
							}).Grow(1)
						})
						// A submit error belongs to the address that failed: the red border and
						// helper text attach to the video or audio URL, never to the optional name.
						ui.Field(c.Key("f-fus-vid"), tr("视频流地址 *"), func() {
							in := lobeInput(c.Key("fus-vid"), &a.chFusionVideoURL, tr("http://...（高画质视频源）"), false, a.fusionURLFieldBad(a.chFusionVideoURL))
							clearOnChange(in, &a.channelFormError)
						}).Error(a.fusionURLFieldError(false))
						ui.Field(c.Key("f-fus-aud"), tr("音频流地址 *"), func() {
							in := lobeInput(c.Key("fus-aud"), &a.chFusionAudioURL, tr("http://...（独立音轨源）"), false, a.fusionURLFieldBad(a.chFusionAudioURL))
							clearOnChange(in, &a.channelFormError)
						}).Error(a.fusionURLFieldError(true))
						ui.Row(c).Gap(12).FillWidth().Children(func() {
							ui.Field(c.Key("f-fus-vdel"), tr("视频偏移（ms）"), func() {
								lobeNumberInput(c.Key("fus-vdel"), &a.chFusionVideoDelay, -5000, 5000, 50, false)
							}).Grow(1)
							ui.Field(c.Key("f-fus-adel"), tr("音频偏移（ms）"), func() {
								lobeNumberInput(c.Key("fus-adel"), &a.chFusionAudioDelay, -5000, 5000, 50, false)
							}).Grow(1)
						})
					})
				}).FillWidth().MaxHeight(maxBodyH)

				ui.Row(c).Justify(ui.End).Shrink(0).Margin(2, 0, 0, 0).Children(func() {
					if action.Button(c.Key("submit-fusion-ch"), tr("保存融合频道"), action.ButtonProps{
						Variant: action.Primary,
					}).Clicked() {
						a.submitFusionChannel()
					}
				})

			case 3:
				if a.channelFormError != "" {
					feedback.Alert(c.Key("add-fav-ch-err"), a.channelFormError, feedback.AlertProps{Type: feedback.Error})
				}
				layout.Block(c, layout.BlockProps{
					Variant: layout.BlockOutlined,
				}).FillWidth().Radius(tk.BorderRadius).Clip().Children(func() {
					layout.ScrollArea(c.Key("add-fav-ch-scroll"), layout.ScrollAreaProps{}, func() {
						ui.Column(c).FillWidth().Padding(6, 12).Gap(4).Children(func() {
							if len(a.favorites) == 0 {
								ui.Column(c).FillWidth().Padding(24, 8).Center().Children(func() {
									ui.Text(c, tr("暂无收藏频道，请先在频道列表中收藏频道")).FontSize(13).TextColor(tk.TextDescription)
								})
								return
							}
							for i, fav := range a.favorites {
								if i > 0 {
									layout.Divider(c, layout.DividerProps{})
								}
								favCh := fav.Channel
								rowKey := fmt.Sprintf("add-fav-row-%d-%s", i, fav.Key)
								btnKey := fmt.Sprintf("add-fav-btn-%d-%s", i, fav.Key)
								ui.Row(c.Key(rowKey)).FillWidth().AlignItems(ui.Center).Gap(8).Padding(5, 0).Children(func() {
									ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
										ui.Text(c, favCh.Name()).FontSize(13).FontWeight(500).TextColor(tk.Text).SingleLine()
										sub := favCh.Group()
										if u := favCh.URL(); u != "" {
											sub = sub + " · " + u
										}
										ui.Text(c, sub).FontSize(11).TextColor(tk.TextDescription).SingleLine()
									})
									if action.Button(c.Key(btnKey), tr("添加"), action.ButtonProps{
										Variant: action.Primary,
										Size:    theme.Small,
									}).Disabled(a.channelModalBusy).Clicked() {
										a.submitFavoriteChannel(favCh)
									}
								})
							}
						})
					}).FillWidth().MaxHeight(maxBodyH)
				})
			}
		})
	})
	if m.Dismissed() {
		a.closeAddChannelModal()
	}
}

func (a *app) submitSingleChannel() {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	cur := a.findConfigByID(a.channelModalCfgID)
	if cur == nil {
		a.channelFormError = tr("目标配置不存在")
		return
	}
	if !isConfigWritable(cur) {
		a.channelFormError = tr("仅本地配置和空白配置支持手动添加频道")
		return
	}
	ch := model.Channel{
		model.KeyURL:        strings.TrimSpace(a.chFormURL),
		model.KeyName:       strings.TrimSpace(a.chFormName),
		model.KeyGroupTitle: strings.TrimSpace(a.chFormGroup),
		model.KeyTvgID:      strings.TrimSpace(a.chFormTvgID),
		model.KeyTvgName:    strings.TrimSpace(a.chFormTvgName),
		model.KeyTvgLogo:    strings.TrimSpace(a.chFormLogo),
	}
	setOpt := func(k, v string) {
		if v = strings.TrimSpace(v); v != "" {
			ch[k] = v
		}
	}
	setOpt(model.KeyHTTPUserAgent, a.chFormUA)
	setOpt(model.KeyHTTPReferrer, a.chFormReferer)
	setOpt(model.KeyHTTPHeader, a.chFormHeaders)
	setOpt(model.KeyCatchup, a.chFormCatchup)
	setOpt(model.KeyCatchupSource, a.chFormCatchupSource)
	if ch[model.KeyCatchupSource] != "" && ch[model.KeyCatchup] == "" {
		ch[model.KeyCatchup] = "default"
	}
	setOpt(model.KeyHTTPProxy, a.chFormHTTPProxy)
	setOpt(model.KeySOCKS5Proxy, a.chFormSOCKS5Proxy)

	a.commitAddedChannelToConfig(cur, ch)
}

func (a *app) submitFavoriteChannel(favCh model.Channel) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	cur := a.findConfigByID(a.channelModalCfgID)
	if cur == nil {
		a.channelFormError = tr("目标配置不存在")
		return
	}
	if !isConfigWritable(cur) {
		a.channelFormError = tr("仅本地配置和空白配置支持手动添加频道")
		return
	}
	if favCh == nil {
		a.channelFormError = tr("目标收藏频道无效")
		return
	}
	cloned := favCh.Clone()
	delete(cloned, model.KeyEntryID)
	a.channelFormError = ""
	a.commitAddedChannelToConfig(cur, cloned)
}

func (a *app) submitFusionChannel() {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	cur := a.findConfigByID(a.channelModalCfgID)
	if cur == nil {
		a.channelFormError = tr("目标配置不存在")
		return
	}
	if !isConfigWritable(cur) {
		a.channelFormError = tr("仅本地配置和空白配置支持手动添加频道")
		return
	}
	vid := strings.TrimSpace(a.chFusionVideoURL)
	aud := strings.TrimSpace(a.chFusionAudioURL)
	if !m3u.IsSupportedStreamURL(vid) || !m3u.IsSupportedStreamURL(aud) {
		a.channelFormError = tr("请填写有效的视频流地址与音频流地址")
		return
	}
	name := strings.TrimSpace(a.chFormName)
	if name == "" {
		name = tr("融合频道")
	}
	ch := model.Channel{
		model.KeyURL:         vid,
		model.KeyName:        name,
		model.KeyGroupTitle:  strings.TrimSpace(a.chFormGroup),
		model.KeyIsFusion:    "1",
		model.KeyFusionVideo: vid,
		model.KeyFusionAudio: aud,
		model.KeyVideoDelay:  strconv.Itoa(int(a.chFusionVideoDelay)),
		model.KeyAudioDelay:  strconv.Itoa(int(a.chFusionAudioDelay)),
	}
	a.commitAddedChannelToConfig(cur, ch)
}

func (a *app) commitAddedChannelToConfig(cur *model.Config, ch model.Channel) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	// Adding one channel to a lazy cold-start config must first load its saved channel
	// list: saving the summary's empty slice would replace every existing channel. Abort
	// with a visible error if the persisted row cannot be read.
	if a.store != nil && !a.ensureConfigChannelsLoaded(cur.ID) {
		a.channelFormError = tr("读取配置失败，请重试")
		return
	}
	const maxAttempts = 4
	for attempt := 0; attempt < maxAttempts; attempt++ {
		cp := cloneConfig(cur)
		if err := source.AddSingleChannel(cp, ch); err != nil {
			a.channelFormError = err.Error()
			return
		}
		if a.store == nil {
			cp.Selected = cur.Selected
			*cur = *cp
			a.markConfigChannelsLoaded(cur.ID)
			a.bumpConfigRev(cur.ID)
			a.closeAddChannelModal()
			a.setNotice(tr("已添加频道「")+ch.Name()+"」", false)
			return
		}
		prep, prepErr := store.PrepareConfigSaveNormalized(cp)
		if prepErr != nil {
			a.channelFormError = tr("保存失败：") + prepErr.Error()
			return
		}
		newRev, err := a.store.SavePreparedConfigCAS(prep, cur.Rev)
		if err == nil {
			cp.Selected = cur.Selected
			cp.Rev = newRev
			*cur = *cp
			a.markConfigChannelsLoaded(cur.ID)
			a.bumpConfigRev(cur.ID)
			a.closeAddChannelModal()
			a.setNotice(tr("已添加频道「")+ch.Name()+"」", false)
			return
		}
		if !errors.Is(err, store.ErrConfigConflict) {
			a.channelFormError = tr("保存失败：") + err.Error()
			return
		}
		fresh, getErr := a.store.GetConfig(cur.ID)
		if getErr != nil {
			a.channelFormError = tr("目标配置不存在或已被删除")
			return
		}
		fresh.NormalizeDefaults()
		fresh.Selected = cur.Selected
		*cur = *fresh
		a.markConfigChannelsLoaded(cur.ID)
		a.bumpConfigRev(cur.ID)
		if !isConfigWritable(cur) {
			a.channelFormError = tr("仅本地配置和空白配置支持手动添加频道")
			return
		}
	}
	a.channelFormError = tr("目标配置正在被其他操作修改，请重试")
}

func (a *app) submitBatchChannelsAsync() {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	cur := a.findConfigByID(a.channelModalCfgID)
	if cur == nil {
		a.channelFormError = tr("目标配置不存在")
		return
	}
	if !isConfigWritable(cur) {
		a.channelFormError = tr("仅本地配置和空白配置支持手动添加频道")
		return
	}
	// A lazy cold-start config carries no channels in memory; the batch must append to the
	// persisted list, not replace it with just the pasted channels.
	if a.store != nil && !a.ensureConfigChannelsLoaded(cur.ID) {
		a.channelFormError = tr("读取配置失败，请重试")
		return
	}
	snippet := a.chFormBatchText
	if strings.TrimSpace(snippet) == "" {
		a.channelFormError = tr("请先粘贴 M3U 或 TXT 频道内容")
		return
	}
	cfgID := cur.ID
	startRev := a.configRevs[cfgID]
	expectedDBRev := cur.Rev
	myGen := a.channelModalGen
	baseSnap := shallowCloneConfig(cur)

	a.channelFormError = ""
	a.channelModalBusy = true

	go func() {
		res, parseErr := m3u.ParseString(snippet)
		var prepared *store.PreparedConfigSave
		var prepErr error
		if parseErr == nil {
			combined := make([]model.Channel, 0, len(baseSnap.Channels)+len(res.Channels))
			combined = append(combined, baseSnap.Channels...)
			combined = append(combined, res.Channels...)
			baseSnap.Channels = combined
			baseSnap.CategoryList = model.MergeCategoriesPreservingExisting(baseSnap.CategoryList, baseSnap.Channels)
			prepared, prepErr = store.PrepareConfigSave(baseSnap)
		}
		a.dispatch(func() {
			if !a.channelModalOpen || a.channelModalGen != myGen {
				return
			}
			if parseErr != nil {
				a.channelModalBusy = false
				a.channelFormError = parseErr.Error()
				return
			}
			if prepErr != nil {
				a.channelModalBusy = false
				a.channelFormError = tr("保存准备失败：") + prepErr.Error()
				return
			}
			live := a.findConfigByID(cfgID)
			if live == nil {
				a.channelModalBusy = false
				a.channelFormError = tr("目标配置不存在或已被删除")
				return
			}
			if !isConfigWritable(live) {
				a.channelModalBusy = false
				a.channelFormError = tr("仅本地配置和空白配置支持手动添加频道")
				return
			}
			if a.configRevs[cfgID] != startRev {
				a.channelModalBusy = false
				a.channelFormError = tr("目标配置在解析期间已变更，请重试")
				return
			}
			prepared.Config.Selected = live.Selected
			if a.store == nil {
				*live = *prepared.Config
				a.markConfigChannelsLoaded(cfgID)
				a.bumpConfigRev(cfgID)
				a.closeAddChannelModal()
				a.setNotice(fmt.Sprintf(tr("已批量添加 %d 个频道"), len(res.Channels)), false)
				return
			}
			st := a.store
			addedCount := len(res.Channels)
			if !a.beginStoreWrite() {
				a.channelModalBusy = false
				return
			}
			go func() {
				newRev, saveErr := st.SavePreparedConfigCAS(prepared, expectedDBRev)
				a.endStoreWrite()
				a.dispatch(func() {
					if saveErr != nil {
						if a.channelModalOpen && a.channelModalGen == myGen {
							a.channelModalBusy = false
							if errors.Is(saveErr, store.ErrConfigConflict) {
								a.channelFormError = tr("目标配置在保存期间已变更或被删除，请重试")
							} else {
								a.channelFormError = tr("保存失败：") + saveErr.Error()
							}
						}
						return
					}
					if liveNow := a.findConfigByID(cfgID); liveNow != nil {
						if a.configRevs[cfgID] == startRev {
							prepared.Config.Selected = liveNow.Selected
							prepared.Config.Rev = newRev
							*liveNow = *prepared.Config
							a.markConfigChannelsLoaded(cfgID)
							a.bumpConfigRev(cfgID)
						} else if liveNow.Rev < newRev {
							a.reloadConfigFromStoreAsync(cfgID, newRev)
						}
						if a.channelModalOpen && a.channelModalGen == myGen {
							a.closeAddChannelModal()
						}
						a.setNotice(fmt.Sprintf(tr("已批量添加 %d 个频道"), addedCount), false)
					} else if a.channelModalOpen && a.channelModalGen == myGen {
						a.channelModalBusy = false
						a.channelFormError = tr("目标配置已被删除")
					}
				})
			}()
		})
	}()
}

func (a *app) renderLANUploadModal(c *ui.Context) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	tk := lobeTokens(c)
	m := lobeModalKeyed(c, "modal-lan-upload", &a.lanModalOpen, func() {
		// Enter on the approval card confirms the queued upload, matching the 确认导入 button.
		c.OnWindowShortcut(ui.Cmd, ui.KeyEnter, func() {
			if a.lanPendingPrepared != nil && a.lanPendingSession == a.lanSessionID && !a.lanConfirmBusy {
				a.confirmPendingLANUpload()
			}
		})
		ui.Column(c).Width(modalClampedWidth(c, 460)).Gap(12).Children(func() {
			lobeModalHeader(c, tr("局域网传源"), false, "lan-close", tr("停止并关闭"), func() {
				a.stopLANUploadServer()
			})

			if a.lanError != "" {
				feedback.Alert(c, a.lanError, feedback.AlertProps{Type: feedback.Error})
			}
			if a.lanURL != "" {
				ui.Text(c, tr("在同一局域网下的浏览器打开以下带临时令牌的地址上传 .m3u / .txt：")).FontSize(12.5).TextColor(tk.TextSecondary)
				layout.Block(c, layout.BlockProps{
					Variant: layout.BlockFilled,
				}).FillWidth().Padding(10, 12).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
						ui.Text(c, a.lanURL).FontSize(12.5).FontWeight(600).Font("monospace").TextColor(tk.Text).Selectable().Grow(1).MinWidth(0)
						action.CopyButton(c.Key("lan-copy-url"), a.lanURL, action.CopyButtonProps{Size: theme.Small}).Shrink(0)
					})
				})
				ui.Text(c, a.lanStatus).FontSize(12).TextColor(tk.TextDescription)
			}

			// Explicit desktop approval card before persisting any LAN-uploaded playlist (Round 15 P1-6).
			// Kept visible even after a transient save error so the user can retry or discard queued uploads.
			if a.lanPendingPrepared != nil && a.lanPendingSession == a.lanSessionID {
				pendingHeading := fmt.Sprintf(tr("待确认导入：「%s」（%d 个频道）"), a.lanPendingTitle, a.lanPendingCount)
				if len(a.lanPendingQueue) > 1 {
					pendingHeading = fmt.Sprintf(tr("待确认导入（剩余 %d 份）：「%s」（%d 个频道）"), len(a.lanPendingQueue), a.lanPendingTitle, a.lanPendingCount)
				}
				layout.Block(c, layout.BlockProps{
					Variant: layout.BlockOutlined,
				}).FillWidth().Radius(tk.BorderRadius).Padding(12, 14).Gap(8).Background(tk.InfoFillTertiary).Border(1, tk.InfoBorder).Children(func() {
					ui.Text(c, pendingHeading).
						FontSize(13).FontWeight(600).TextColor(tk.TextHeading)
					ui.Row(c).Justify(ui.End).Gap(8).Children(func() {
						if action.Button(c.Key("lan-discard"), tr("忽略"), action.ButtonProps{
							Variant: action.Default,
							Size:    theme.Small,
						}).Disabled(a.lanConfirmBusy).Clicked() {
							a.discardPendingLANUpload()
						}
						if action.Button(c.Key("lan-confirm"), tr("确认导入"), action.ButtonProps{
							Variant: action.Primary,
							Size:    theme.Small,
						}).Disabled(a.lanConfirmBusy).Clicked() {
							a.confirmPendingLANUpload()
						}
					})
				})
			}
		})
	})
	if m.Dismissed() {
		a.stopLANUploadServer()
	}
}

// renderDeleteConfirmDialog renders the guarded config-deletion confirmation. MyGo's
// AlertDialog moves its focus to the default button when the user clicks the dialog title, so a
// following Enter could confirm a deletion the user never chose. Here Cancel is built first,
// takes the focus and is the dialog's Enter default, while the confirm button ignores the
// keyboard: only an explicit click on it deletes. Escape and a click outside the panel close
// the dialog without deleting.
func (a *app) renderDeleteConfirmDialog(c *ui.Context) {
	if !a.deleteConfirmOpen {
		// The keyed modal claims no key while closed; an early return keeps "modal-delete-cfg"
		// from being consumed by the next sibling.
		return
	}
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	tk := lobeTokens(c)
	title := tr("删除配置「") + a.deleteConfirmCfgTitle + "」"
	lobeModalKeyed(c, "modal-delete-cfg", &a.deleteConfirmOpen, func() {
		ui.Column(c).Width(420).Gap(12).Children(func() {
			ui.Text(c, title).FontSize(15).FontWeight(600).TextColor(tk.TextHeading)
			ui.Text(c, tr("删除后无法恢复，请问您确定删除该配置吗？")).FontSize(13).TextColor(tk.TextSecondary).Width(0).MinWidthPercent(100)
			ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
				cancel := action.Button(c.Key("modal-delete-cfg-cancel"), tr("取消"), action.ButtonProps{
					Variant: action.Filled,
				}).AutoFocus()
				if cancel.Clicked() {
					a.deleteConfirmOpen = false
				}
				confirm := action.Button(c.Key("modal-delete-cfg-confirm"), tr("确认删除"), action.ButtonProps{
					Variant: action.Default,
				}).TextColor(tk.Error)
				confirm.HandleInput(func(ev ui.InputEvent) bool {
					if ev.Kind != ui.InputKeyDown || ev.Mods != 0 {
						return false
					}
					switch ev.Key {
					case ui.KeyEnter:
						// The keyboard default of a destructive dialog is always Cancel,
						// wherever Tab left the focus.
						a.deleteConfirmOpen = false
						return true
					case ui.KeySpace:
						// Space activates a focused button as Enter does; this one asks for a
						// click.
						return true
					}
					return false
				})
				if confirm.Clicked() {
					id := a.deleteConfirmCfgID
					a.deleteConfirmOpen = false
					if err := a.deleteConfig(id); err != nil {
						a.deleteConfirmOpen = true
					}
				}
			})
		})
	})
}

func (a *app) renderEditChannelModal(c *ui.Context) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	winW, winH := c.Size()
	modalW := float32(500)
	if winW > 0 {
		modalW = min(modalW, max(float32(320), winW-48))
	}
	maxBodyH := float32(310)
	if winH > 0 {
		overhead := float32(180)
		if a.editChIsFav {
			overhead = 230
		}
		maxBodyH = min(maxBodyH, max(float32(140), winH-overhead))
	}
	lobeModalKeyed(c, "modal-edit-ch", &a.editChModalOpen, func() {
		c.OnWindowShortcut(ui.Cmd, ui.KeyEnter, a.saveEditedChannel)
		ui.Column(c).Width(modalW).Gap(12).Children(func() {
			title := tr("编辑频道")
			if a.editChIsFav {
				title = tr("编辑收藏频道")
			}
			lobeModalHeader(c, title, false, "edit-ch-close", tr("取消"), func() {
				a.editChModalOpen = false
			})

			if a.editChIsFav {
				feedback.Alert(c.Key("edit-ch-fav-note"), tr("修改仅保存到收藏，不影响来源配置中的频道"), feedback.AlertProps{
					Type: feedback.Info,
				})
			}

			layout.ScrollArea(c.Key("edit-ch-scroll"), layout.ScrollAreaProps{}, func() {
				ui.Column(c).FillWidth().Gap(10).Padding(0, 4, 4, 0).Children(func() {
					ui.Field(c.Key("f-edit-name"), tr("频道名称 *"), func() {
						in := lobeInput(c.Key("edit-ch-name"), &a.editChName, "", false, a.editChError != "")
						clearOnChange(in, &a.editChError)
						if in.Submitted() {
							a.saveEditedChannel()
						}
					}).Error(a.editChError)

					if a.editChIsFusion {
						ui.Field(c.Key("f-edit-fusion-video"), tr("融合视频流地址 *"), func() {
							in := lobeInput(c.Key("edit-ch-fusion-video"), &a.editChFusionVideo, "https://...", false, false)
							clearOnChange(in, &a.editChError)
							if in.Submitted() {
								a.saveEditedChannel()
							}
						})
						ui.Field(c.Key("f-edit-fusion-audio"), tr("融合音频流地址 *"), func() {
							in := lobeInput(c.Key("edit-ch-fusion-audio"), &a.editChFusionAudio, "https://...", false, false)
							clearOnChange(in, &a.editChError)
							if in.Submitted() {
								a.saveEditedChannel()
							}
						})
						ui.Row(c).Gap(10).FillWidth().Children(func() {
							ui.Field(c.Key("f-edit-vdelay"), tr("视频延迟 (ms)"), func() {
								in := lobeInput(c.Key("edit-ch-vdelay"), &a.editChVideoDelay, "0", false, false)
								clearOnChange(in, &a.editChError)
							}).Grow(1)
							ui.Field(c.Key("f-edit-adelay"), tr("音频延迟 (ms)"), func() {
								in := lobeInput(c.Key("edit-ch-adelay"), &a.editChAudioDelay, "0", false, false)
								clearOnChange(in, &a.editChError)
							}).Grow(1)
						})
					} else {
						ui.Field(c.Key("f-edit-url"), tr("频道链接 *"), func() {
							in := lobeInput(c.Key("edit-ch-url"), &a.editChURL, "", false, a.editChError != "")
							clearOnChange(in, &a.editChError)
							if in.Submitted() {
								a.saveEditedChannel()
							}
						})
					}

					ui.Field(c.Key("f-edit-group"), tr("分组名称"), func() {
						in := lobeInput(c.Key("edit-ch-group"), &a.editChGroup, "", false, false)
						clearOnChange(in, &a.editChError)
					})

					ui.Row(c).Gap(10).FillWidth().Children(func() {
						ui.Field(c.Key("f-edit-tvgid"), "EPG ID (tvg-id)", func() {
							in := lobeInput(c.Key("edit-ch-tvgid"), &a.editChTvgID, "", false, false)
							clearOnChange(in, &a.editChError)
						}).Grow(1)
						ui.Field(c.Key("f-edit-tvgname"), tr("EPG 名称 (tvg-name)"), func() {
							in := lobeInput(c.Key("edit-ch-tvgname"), &a.editChTvgName, "", false, false)
							clearOnChange(in, &a.editChError)
						}).Grow(1)
					})

					ui.Field(c.Key("f-edit-logo"), tr("台标链接 (tvg-logo)"), func() {
						ui.Row(c).FillWidth().AlignItems(ui.End).Gap(8).Children(func() {
							ui.Column(c).Grow(1).MinWidth(0).Children(func() {
								in := lobeInput(c.Key("edit-ch-logo"), &a.editChLogo, "", false, false)
								clearOnChange(in, &a.editChError)
							})
							a.renderEditChannelLogoImportButton(c)
						})
					})

					ui.Row(c).Gap(10).FillWidth().Children(func() {
						ui.Field(c.Key("f-edit-ua"), "User-Agent", func() {
							in := lobeInput(c.Key("edit-ch-ua"), &a.editChUA, tr("可选"), false, false)
							clearOnChange(in, &a.editChError)
						}).Grow(1)
						ui.Field(c.Key("f-edit-ref"), "Referer", func() {
							in := lobeInput(c.Key("edit-ch-ref"), &a.editChReferer, tr("可选"), false, false)
							clearOnChange(in, &a.editChError)
						}).Grow(1)
					})

					ui.Field(c.Key("f-edit-headers"), tr("自定义请求头 (每行 Key: Value)"), func() {
						in := lobeTextArea(c.Key("edit-ch-headers"), &a.editChHeaders, tr("每行一条 Key: Value"), 2, 4, false, false)
						clearOnChange(in, &a.editChError)
					})

					ui.Row(c).Gap(10).FillWidth().Children(func() {
						ui.Field(c.Key("f-edit-catchup-mode"), tr("回看模式 (catchup)"), func() {
							lobeSelectOptions(c.Key("edit-ch-catchup-mode"), &a.editChCatchup, catchupModeSelectOptions(a.settings.language, a.editChCatchup), 0, false)
						}).Width(150)
						ui.Field(c.Key("f-edit-catchup"), tr("回看模板 (catchup-source)"), func() {
							in := lobeInput(c.Key("edit-ch-catchup"), &a.editChCatchupSource, tr("可选"), false, false)
							clearOnChange(in, &a.editChError)
						}).Grow(1)
					})

					ui.Row(c).Gap(10).FillWidth().Children(func() {
						ui.Field(c.Key("f-edit-hproxy"), tr("HTTP 代理"), func() {
							in := lobeInput(c.Key("edit-ch-hproxy"), &a.editChHTTPProxy, tr("可选"), false, false)
							clearOnChange(in, &a.editChError)
						}).Grow(1)
						ui.Field(c.Key("f-edit-s5proxy"), tr("SOCKS5 代理"), func() {
							in := lobeInput(c.Key("edit-ch-s5proxy"), &a.editChSOCKS5Proxy, tr("可选"), false, false)
							clearOnChange(in, &a.editChError)
						}).Grow(1)
					})
				})
			}).FillWidth().MaxHeight(maxBodyH)

			ui.Row(c).Justify(ui.End).Shrink(0).Margin(2, 0, 0, 0).Children(func() {
				if action.Button(c.Key("edit-ch-save"), tr("保存修改"), action.ButtonProps{
					Variant: action.Primary,
				}).Clicked() {
					a.saveEditedChannel()
				}
			})
		})
	})
}

// editChannelLogoImportScope snapshots, on the UI thread, the Edit Channel form an asynchronous
// logo import started from plus every localized string its picker and notices show. The worker
// never reads a.settings or the live form, so a language change, a close or a switch to another
// channel while the picker is up can neither race it nor let it write the wrong form.
type editChannelLogoImportScope struct {
	gen     uint64
	cfgID   string
	origKey string
	chName  string
	win     *mygo.Window

	pickerTitle     string
	pickerFilter    string
	pickerErrPrefix string
	importErrPrefix string
	successTemplate string
	staleNotice     string
	noNameNotice    string
}

// renderEditChannelLogoImportButton renders the 导入本地台标... button in the Edit Channel
// modal's logo field, so editing a channel can import a logo the same way adding one does.
func (a *app) renderEditChannelLogoImportButton(c *ui.Context) {
	btn := action.Button(c.Key("edit-ch-logo-import"), a.locText("导入本地台标..."), action.ButtonProps{
		Variant: action.Default,
		Size:    theme.Small,
	})
	btn.Tooltip(a.locText("从本地选择 png、jpg、jpeg 或 webp 图片，复制到内置台标目录"))
	if btn.Clicked() {
		scope := a.captureEditChannelLogoImport()
		go a.importEditChannelLogoFromFile(scope)
	}
}

// captureEditChannelLogoImport records the form generation, channel identity and localized
// strings of an import, on the UI thread, before the blocking file picker starts.
func (a *app) captureEditChannelLogoImport() editChannelLogoImportScope {
	return editChannelLogoImportScope{
		gen:             a.editChannelModalGen(),
		cfgID:           a.editChCfgID,
		origKey:         a.editChOrigKey,
		chName:          strings.TrimSpace(a.editChName),
		win:             a.mainWindow(),
		pickerTitle:     a.locText("选择本地台标图片"),
		pickerFilter:    a.locText("台标图片"),
		pickerErrPrefix: a.locText("打开文件对话框失败："),
		importErrPrefix: a.locText("导入台标失败："),
		successTemplate: a.locText("已导入台标：%s"),
		staleNotice:     a.locText("频道编辑窗口已关闭或已切换，已取消台标导入"),
		noNameNotice:    a.locText("频道名称不能为空"),
	}
}

// sameEditChannelLogoForm reports whether scope still names the open Edit Channel form: the
// same form generation, channel and unedited name it was started from.
func (a *app) sameEditChannelLogoForm(scope editChannelLogoImportScope) bool {
	if !a.editChModalOpen || a.editChannelModalGen() != scope.gen {
		return false
	}
	if a.editChCfgID != scope.cfgID || a.editChOrigKey != scope.origKey {
		return false
	}
	return strings.TrimSpace(a.editChName) == scope.chName
}

// importEditChannelLogoFromFile opens the image picker and stores the chosen file as the edited
// channel's logo. The shared import flow writes the Add form's logo state, so this saves and
// restores chFormLogo around it and keeps the result in editChLogo. A picker that returns after
// the modal was closed or reopened for another channel writes nothing.
func (a *app) importEditChannelLogoFromFile(scope editChannelLogoImportScope) {
	// A cleared Edit Channel name must never reach the shared importer: applyCustomLogoFile
	// falls back to the Add Channel draft's name, which would store this logo under an
	// unrelated channel. Refuse before opening the picker.
	if strings.TrimSpace(scope.chName) == "" {
		a.dispatch(func() {
			a.setNotice(scope.noNameNotice, true)
		})
		return
	}
	paths, err := pickLogoFile(mygo.OpenDialogOptions{
		Parent: scope.win,
		Title:  scope.pickerTitle,
		Filters: []mygo.FileFilter{
			{Name: scope.pickerFilter, Extensions: []string{"png", "jpg", "jpeg", "webp"}},
		},
	})
	if err != nil {
		a.dispatch(func() {
			a.setNotice(scope.pickerErrPrefix+err.Error(), true)
		})
		return
	}
	if len(paths) == 0 {
		return
	}
	a.dispatch(func() {
		if !a.sameEditChannelLogoForm(scope) {
			a.setNotice(scope.staleNotice, true)
			return
		}
		prev := a.chFormLogo
		dest, applyErr := a.applyCustomLogoFile(paths[0], scope.chName)
		a.chFormLogo = prev
		if applyErr != nil {
			a.setNotice(scope.importErrPrefix+applyErr.Error(), true)
			return
		}
		a.editChLogo = dest
		a.setNotice(fmt.Sprintf(scope.successTemplate, filepath.Base(dest)), false)
		a.invalidateOtherWindows()
	})
}

func isValidEditableChannelURL(rawURL, origURL string) bool {
	if m3u.IsSupportedStreamURL(rawURL) {
		return true
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(origURL)), "file://") &&
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(rawURL)), "file://") {
		raw := strings.TrimSpace(rawURL)
		if strings.ContainsAny(raw, "\r\n\t") {
			return false
		}
		u, err := url.Parse(raw)
		return err == nil && strings.EqualFold(u.Scheme, "file") && u.Path != ""
	}
	return false
}

func (a *app) applyEditedChannelExtras(ch model.Channel) {
	setOrDel := func(k, v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			delete(ch, k)
		} else {
			ch[k] = v
		}
	}
	setOrDel(model.KeyTvgID, a.editChTvgID)
	setOrDel(model.KeyTvgName, a.editChTvgName)
	setOrDel(model.KeyTvgLogo, a.editChLogo)
	setOrDel(model.KeyHTTPUserAgent, a.editChUA)
	setOrDel(model.KeyHTTPReferrer, a.editChReferer)
	setOrDel(model.KeyHTTPHeader, a.editChHeaders)
	setOrDel(model.KeyCatchup, a.editChCatchup)
	setOrDel(model.KeyCatchupSource, a.editChCatchupSource)
	if ch[model.KeyCatchupSource] != "" && strings.TrimSpace(ch[model.KeyCatchup]) == "" {
		ch[model.KeyCatchup] = "default"
	}
	setOrDel(model.KeyHTTPProxy, a.editChHTTPProxy)
	setOrDel(model.KeySOCKS5Proxy, a.editChSOCKS5Proxy)
	if a.editChIsFusion {
		ch[model.KeyIsFusion] = "1"
		setOrDel(model.KeyFusionVideo, a.editChFusionVideo)
		setOrDel(model.KeyFusionAudio, a.editChFusionAudio)
		setOrDel(model.KeyVideoDelay, a.editChVideoDelay)
		setOrDel(model.KeyAudioDelay, a.editChAudioDelay)
	}
}

func (a *app) saveEditedChannel() {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	name := strings.TrimSpace(a.editChName)
	rawURL := strings.TrimSpace(a.editChURL)
	if name == "" {
		a.editChError = tr("频道名称不能为空")
		return
	}
	if a.editChIsFusion {
		vid := strings.TrimSpace(a.editChFusionVideo)
		aud := strings.TrimSpace(a.editChFusionAudio)
		origVid := a.editChOrigSnap[model.KeyFusionVideo]
		if origVid == "" {
			origVid = a.editChOrigURL
		}
		if !isValidEditableChannelURL(vid, origVid) || !isValidEditableChannelURL(aud, a.editChOrigSnap[model.KeyFusionAudio]) {
			a.editChError = tr("请填写有效的视频流地址与音频流地址")
			return
		}
		if vd := strings.TrimSpace(a.editChVideoDelay); vd != "" {
			if _, err := strconv.Atoi(vd); err != nil {
				a.editChError = tr("视频延迟必须为整数（毫秒）")
				return
			}
		}
		if ad := strings.TrimSpace(a.editChAudioDelay); ad != "" {
			if _, err := strconv.Atoi(ad); err != nil {
				a.editChError = tr("音频延迟必须为整数（毫秒）")
				return
			}
		}
		rawURL = vid
		a.editChURL = vid
	} else if !isValidEditableChannelURL(rawURL, a.editChOrigURL) {
		a.editChError = tr("请输入有效的直播流地址（http/https/rtsp/rtmp/rtp 等）")
		return
	}
	group := strings.TrimSpace(a.editChGroup)
	if group == "" {
		group = model.DefaultUncategorizedGroup
	}

	if a.editChIsFav {
		idx := -1
		for i := range a.favorites {
			if a.favorites[i].Key == a.editChOrigKey {
				idx = i
				break
			}
		}
		if idx < 0 {
			a.editChError = tr("目标收藏频道不存在或已被取消收藏")
			return
		}
		// Base the edit on the row the modal loaded (its snapshot), not on whatever the
		// in-memory list holds now: a backup restore can replace the row while the editor is
		// open, and the save below must report that instead of inheriting restored fields.
		expected, snapOK := a.favoriteEditSnapshot()
		if !snapOK || expected.Key != a.editChOrigKey {
			expected = model.Favorite{
				Key:       a.editChOrigKey,
				Channel:   a.editChOrigSnap.Clone(),
				Seq:       a.favorites[idx].Seq,
				CreatedAt: a.favorites[idx].CreatedAt,
			}
		}
		updated := expected.Channel.Clone()
		updated[model.KeyName] = name
		updated[model.KeyURL] = rawURL
		updated[model.KeyGroupTitle] = group
		a.applyEditedChannelExtras(updated)
		newKey := updated.RecomputeKey()
		updated[model.KeyEntryID] = newKey
		updatedFav := model.Favorite{
			Key:       newKey,
			Channel:   updated,
			Seq:       expected.Seq,
			CreatedAt: expected.CreatedAt,
		}
		if a.store != nil {
			if err := a.saveFavoriteChecked(a.editChOrigKey, expected, updatedFav); err != nil {
				// Show what is actually stored now, so the user can reopen the row and redo
				// the edit on top of the restored data rather than overwrite it.
				a.reloadFavoritesAfterSave()
				switch {
				case errors.Is(err, store.ErrFavoriteNotFound):
					a.editChError = tr("目标收藏频道不存在或已被取消收藏")
				case errors.Is(err, store.ErrFavoriteConflict):
					a.editChError = tr("保存失败：") + store.ErrFavoriteConflict.Error()
				default:
					a.editChError = tr("保存失败：") + err.Error()
				}
				return
			}
			a.reloadFavoritesAfterSave()
		} else {
			var merged []model.Favorite
			for i, f := range a.favorites {
				if i == idx {
					merged = append(merged, updatedFav)
					continue
				}
				if f.Key == newKey {
					continue
				}
				merged = append(merged, f)
			}
			a.favorites = merged
			a.favoritesRev++
			a.rebuildFavoriteIndex()
		}
		a.favSelectedID = newKey
		a.editChModalOpen = false
		a.clearFavoriteEditSnapshot()
		a.setNotice(tr("已更新收藏频道「")+name+"」", false)
		return
	}

	cur := a.findConfigByID(a.editChCfgID)
	if cur == nil {
		a.editChError = tr("目标配置不存在或已被删除")
		return
	}
	if a.store != nil && !a.ensureConfigChannelsLoaded(cur.ID) {
		a.editChError = tr("读取配置失败，请重试")
		return
	}

	// 3-way field merge: preserve freshly refreshed fields the user didn't edit, and reject competing edits.
	mergeField := func(ch model.Channel, key, curVal, origVal, newVal string, optional bool) bool {
		origT := strings.TrimSpace(origVal)
		newT := strings.TrimSpace(newVal)
		curT := strings.TrimSpace(curVal)
		if newT == origT || newT == curT {
			return true
		}
		if curT != origT {
			return false
		}
		if optional && newT == "" {
			delete(ch, key)
		} else {
			ch[key] = newT
		}
		return true
	}

	const maxAttempts = 4
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt == 0 && a.configRevs[cur.ID] != a.editChConfigRev {
			if a.store != nil {
				if fresh, err := a.store.GetConfig(cur.ID); err == nil {
					fresh.NormalizeDefaults()
					fresh.Selected = cur.Selected
					*cur = *fresh
					a.bumpConfigRev(cur.ID)
				}
			}
		}
		cp := cloneConfig(cur)
		idx := -1
		for i, ch := range cp.Channels {
			if ch.EntryID() == a.editChEntryID {
				idx = i
				break
			}
		}
		if idx < 0 {
			a.editChError = tr("目标频道在刷新后已变更或被移除，请关闭后重新选择")
			return
		}
		ch := cp.Channels[idx]
		orig := a.editChOrigSnap
		ok := mergeField(ch, model.KeyName, ch.Name(), a.editChOrigName, name, false) &&
			mergeField(ch, model.KeyURL, ch.URL(), a.editChOrigURL, rawURL, false) &&
			mergeField(ch, model.KeyGroupTitle, ch.Group(), a.editChOrigGroup, group, false) &&
			mergeField(ch, model.KeyTvgID, ch[model.KeyTvgID], a.editChOrigTvgID, a.editChTvgID, true) &&
			mergeField(ch, model.KeyTvgName, ch[model.KeyTvgName], orig[model.KeyTvgName], a.editChTvgName, true) &&
			mergeField(ch, model.KeyTvgLogo, ch[model.KeyTvgLogo], a.editChOrigLogo, a.editChLogo, true) &&
			mergeField(ch, model.KeyHTTPUserAgent, ch[model.KeyHTTPUserAgent], orig[model.KeyHTTPUserAgent], a.editChUA, true) &&
			mergeField(ch, model.KeyHTTPReferrer, ch[model.KeyHTTPReferrer], orig[model.KeyHTTPReferrer], a.editChReferer, true) &&
			mergeField(ch, model.KeyHTTPHeader, ch[model.KeyHTTPHeader], orig[model.KeyHTTPHeader], a.editChHeaders, true) &&
			mergeField(ch, model.KeyCatchup, ch[model.KeyCatchup], orig[model.KeyCatchup], a.editChCatchup, true) &&
			mergeField(ch, model.KeyCatchupSource, ch[model.KeyCatchupSource], orig[model.KeyCatchupSource], a.editChCatchupSource, true) &&
			mergeField(ch, model.KeyHTTPProxy, ch[model.KeyHTTPProxy], orig[model.KeyHTTPProxy], a.editChHTTPProxy, true) &&
			mergeField(ch, model.KeySOCKS5Proxy, ch[model.KeySOCKS5Proxy], orig[model.KeySOCKS5Proxy], a.editChSOCKS5Proxy, true)
		if ok && a.editChIsFusion {
			origVid := orig[model.KeyFusionVideo]
			if origVid == "" {
				origVid = a.editChOrigURL
			}
			curVid := ch[model.KeyFusionVideo]
			if curVid == "" {
				curVid = ch.URL()
			}
			ch[model.KeyIsFusion] = "1"
			ok = mergeField(ch, model.KeyFusionVideo, curVid, origVid, a.editChFusionVideo, false) &&
				mergeField(ch, model.KeyFusionAudio, ch[model.KeyFusionAudio], orig[model.KeyFusionAudio], a.editChFusionAudio, false) &&
				mergeField(ch, model.KeyVideoDelay, ch[model.KeyVideoDelay], orig[model.KeyVideoDelay], a.editChVideoDelay, true) &&
				mergeField(ch, model.KeyAudioDelay, ch[model.KeyAudioDelay], orig[model.KeyAudioDelay], a.editChAudioDelay, true)
		}
		if !ok {
			a.editChError = tr("目标频道在刷新后已变更，请关闭后重新编辑")
			return
		}
		if strings.TrimSpace(ch[model.KeyCatchupSource]) != "" && strings.TrimSpace(ch[model.KeyCatchup]) == "" {
			ch[model.KeyCatchup] = "default"
		}
		ch.RecomputeKey()
		cp.Channels[idx] = ch
		cp.CategoryList = model.MergeCategoriesPreservingExisting(cp.CategoryList, cp.Channels)
		cp.NormalizeDefaults()

		if a.store == nil {
			cp.Selected = cur.Selected
			*cur = *cp
			a.bumpConfigRev(cur.ID)
			a.editChModalOpen = false
			a.setNotice(tr("已更新频道「")+name+"」", false)
			return
		}
		prep, prepErr := store.PrepareConfigSaveNormalized(cp)
		if prepErr != nil {
			a.editChError = tr("保存失败：") + prepErr.Error()
			return
		}
		newRev, err := a.store.SavePreparedConfigCAS(prep, cur.Rev)
		if err == nil {
			cp.Selected = cur.Selected
			cp.Rev = newRev
			*cur = *cp
			a.bumpConfigRev(cur.ID)
			a.editChModalOpen = false
			a.setNotice(tr("已更新频道「")+name+"」", false)
			return
		}
		if !errors.Is(err, store.ErrConfigConflict) {
			a.editChError = tr("保存失败：") + err.Error()
			return
		}
		fresh, getErr := a.store.GetConfig(cur.ID)
		if getErr != nil {
			a.editChError = tr("目标配置不存在或已被删除")
			return
		}
		fresh.NormalizeDefaults()
		fresh.Selected = cur.Selected
		*cur = *fresh
		a.bumpConfigRev(cur.ID)
	}
	a.editChError = tr("目标配置正在被其他操作修改，请重试")
}
