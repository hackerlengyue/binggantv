package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/choice"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
	"github.com/lobehub/lobe-mygo/pkg/field"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"binggantv/internal/epg"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/parser/m3u"
	"binggantv/internal/source"
	"binggantv/internal/store"
	"golang.org/x/net/http/httpguts"
)

const proxyChoiceDirect = "__direct__"

// modalLinkProbe holds the Smart Add / Quick Play link classification state for one URL.
type modalLinkProbe struct {
	checking               bool
	kind                   source.SniffOutcomeKind
	detail, url            string
	headers                map[string]string
	httpProxy, socks5Proxy string
}

type appLinkProbes struct {
	mu                        sync.Mutex
	add, quick                modalLinkProbe
	addCtx                    context.Context
	addCancel                 context.CancelFunc
	addProbeSeq, addSubmitSeq uint64
	quickSeq                  uint64
}

// playlistSnifferCache caches Smart Add sniffers keyed by transport policy.
type playlistSnifferCache struct {
	mu      sync.Mutex
	keys    []string
	entries map[string]*playlistSnifferEntry
}

type playlistSnifferEntry struct {
	sniffer    *source.PlaylistSniffer
	cleanup    func()
	cacheValid func(string) bool
}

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

// playlistSnifferForPolicyKeyValidated returns the cached sniffer for key with
// deferred client construction and optional drift validation (used by
// system-proxy snapshots so a drifted native proxy never caches or replays
// another route's classification).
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

// playlistSnifferPolicyRoute names the transport policy a probe through cfg uses.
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
			return "sys:native", nil
		}
		snap := source.CaptureSystemProxySnapshot()
		return "sys:" + snap.TransportKey(strings.TrimSpace(probeURL)), snap
	default:
		return "direct", nil
	}
}

func (a *app) playlistSnifferForRequest(cfg *model.Config, probeURL string, baseClient *http.Client) *source.PlaylistSniffer {
	key, snap := a.playlistSnifferPolicyRoute(cfg, probeURL)
	if key == "sys:native" {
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

func (a *app) playlistSnifferForChannelRequest(ch model.Channel, probeURL string, baseClient *http.Client) *source.PlaylistSniffer {
	if proxyURL, err := a.resolveProxyURLForChannel(nil, ch); err == nil && proxyURL != "" {
		return a.playlistSnifferForPolicyKey("proxy:ch:"+proxyURL, baseClient)
	}
	if a.disableSystemProxyForChannel(nil, ch) {
		return a.playlistSnifferForPolicyKey("direct", baseClient)
	}
	return a.playlistSnifferForRequest(nil, probeURL, baseClient)
}

type duplicateConfigPrompt struct {
	mu                                 sync.Mutex
	open, skipDetect                   bool
	kind, fingerprint, title, approved string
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
// the user can answer it. skipDetect carries the caller's sniff decision into the dialog,
// so 仍然添加 replays exactly the submit the user asked for (BUG-019).
func (a *app) promptDuplicateConfig(kind, fingerprint, title string) {
	a.promptDuplicateConfigWithDetect(kind, fingerprint, title, true)
}

func (a *app) promptDuplicateConfigWithDetect(kind, fingerprint, title string, skipDetect bool) {
	defer a.publishUI(changeModal)
	p := a.duplicateConfigPromptForApp()
	p.mu.Lock()
	p.open = true
	p.kind = kind
	p.fingerprint = fingerprint
	p.title = title
	p.skipDetect = skipDetect
	p.mu.Unlock()
	a.addModalBusy = false
}

func (a *app) duplicateConfigPromptOpen() bool {
	v, ok := duplicateConfigPrompts.Load(a)
	if !ok {
		return false
	}
	p := v.(*duplicateConfigPrompt)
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
	mac = strings.TrimSpace(mac)
	if len(mac) == 12 && !strings.ContainsAny(mac, ":-.") {
		mac = mac[:2] + ":" + mac[2:4] + ":" + mac[4:6] + ":" + mac[6:8] + ":" + mac[8:10] + ":" + mac[10:]
	}
	hw, err := net.ParseMAC(mac)
	if err != nil || len(hw) != 6 {
		return ""
	}
	return strings.ToUpper(hw.String())
}

// findDuplicateConfig reports an existing non-archived config that the pending add would
// duplicate: the same remote URL, the same Xtream host + username, or the same Stalker
// portal + MAC (APTV Ch. 14.1 duplicateConfig).
func (a *app) findDuplicateConfig(kind, urlKey, username, mac string) *model.Config {
	mac = normalizeStalkerMAC(mac)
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
			if cfg.Type == model.ConfigTypeStalker && mac != "" && normalizeStalkerMAC(cfg.Password) == mac {
				return cfg
			}
		}
	}
	return nil
}

// dismissDuplicateConfig clears the pending duplicate-config prompt without
// approving it.
func (a *app) dismissDuplicateConfig() {
	p := a.duplicateConfigPromptForApp()
	p.mu.Lock()
	p.open = false
	p.mu.Unlock()
	a.publishUI(changeModal)
}

// approveDuplicateConfig consumes the explicit 仍然添加 choice and replays the
// same submit the user asked for.
func (a *app) approveDuplicateConfig() {
	p := a.duplicateConfigPromptForApp()
	p.mu.Lock()
	kind, fingerprint, skipDetect := p.kind, p.fingerprint, p.skipDetect
	p.open = false
	p.approved = kind + "\x00" + fingerprint
	p.mu.Unlock()
	a.publishUI(changeModal)
	switch kind {
	case "remote":
		if skipDetect {
			a.submitRemoteConfigAsSubscription()
			return
		}
		a.submitRemoteConfig()
	case "xtream":
		a.submitXtreamConfig()
	case "stalker":
		a.submitStalkerConfig()
	}
}

func mountConfirmAlertModal(w *windowSignals, key string, open *ui.Signal[bool], onDismiss func(), title, body, cancelLbl, confirmLbl func() string, onConfirm func()) {
	lobeModalKeyed(key, open, onDismiss, func() {
		ui.DynamicOn(func() string { return string(w.appearance.resolvedLang.Get()) }, func(string) {
			ui.Column().Style(a9ModalWidth(w, 420), s.Gap(12)).Children(func() {
				ui.Text(title).Style(s.FontSize(15), s.FontWeight(600), a9HeadingTextStyle())
				ui.Text(body).Style(s.FontSize(13), a9SecondaryTextStyle(), s.MinWidth(s.Percent(100)))
				ui.Row().Style(s.Width(s.Fill), s.Justify(s.End), s.Gap(8)).Children(func() {
					action.Button(cancelLbl, action.ButtonProps{Variant: action.Filled}).AutoFocus().OnClick(func() {
						open.Set(false)
						onDismiss()
					})
					action.Button(confirmLbl, action.ButtonProps{Variant: action.Default}).Style(a9ErrorTextStyle()).OnClick(func() {
						open.Set(false)
						onConfirm()
					})
				})
			})
		})
	})
}

func (a *app) mountDuplicateConfigAlert(w *windowSignals, f *modalFormSignals) {
	tr := trFunc(w)
	mountConfirmAlertModal(w, "alert-dup-config", f.dupOpen, a.dismissDuplicateConfig,
		func() string { return i18n.TForLang(w.appearance.resolvedLang.Get(), "已存在相同的配置") },
		func() string {
			return fmt.Sprintf(i18n.TForLang(w.appearance.resolvedLang.Get(), "配置「%s」已存在，仍然添加会创建一条重复的配置。确定继续吗？"), f.dupTitle.Get())
		},
		tr("取消"), tr("仍然添加"), a.approveDuplicateConfig)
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

func (a *app) invalidateAddLinkProbe() {
	p := a.linkProbes()
	p.mu.Lock()
	if p.addSubmitSeq == 0 {
		p.addProbeSeq++
		p.add = modalLinkProbe{}
		if p.addCancel != nil {
			p.addCancel()
			p.addCtx, p.addCancel = nil, nil
		}
	}
	p.mu.Unlock()
}

func (a *app) addConfigRequestContext() context.Context {
	p := a.linkProbes()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.addCtx == nil {
		p.addCtx, p.addCancel = context.WithCancel(a.baseContext())
	}
	return p.addCtx
}

func (a *app) beginAddLinkProbe() uint64 {
	p := a.linkProbes()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.addProbeSeq++
	return p.addProbeSeq
}

func (a *app) beginAddConfigSubmit() uint64 {
	p := a.linkProbes()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.addProbeSeq++
	p.addSubmitSeq = p.addProbeSeq
	if p.add.checking {
		p.add = modalLinkProbe{}
	}
	return p.addSubmitSeq
}

func (a *app) endAddConfigSubmit(seq uint64) {
	if seq == 0 {
		return
	}
	p := a.linkProbes()
	p.mu.Lock()
	if p.addSubmitSeq == seq {
		p.addSubmitSeq = 0
	}
	p.mu.Unlock()
}

func (a *app) addLinkProbeOwner() (seq uint64, submitting bool) {
	p := a.linkProbes()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.addProbeSeq, p.addSubmitSeq != 0
}

func (a *app) addLinkProbeOwnedBy(seq uint64) bool {
	p := a.linkProbes()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.addProbeSeq == seq && p.addSubmitSeq == 0
}

func (a *app) addSubmitOwnsForm(seq, epoch uint64) bool {
	p := a.linkProbes()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.addProbeSeq == seq && p.addSubmitSeq == seq && epoch == a.storeEpoch.Load()
}

func (a *app) addConfigSubmitBlocked() bool { return a.addModalBusy || a.duplicateConfigPromptOpen() }

func (a *app) setQuickLinkProbe(probe modalLinkProbe) {
	p := a.linkProbes()
	p.mu.Lock()
	p.quick = probe
	p.mu.Unlock()
}

func probeViewForURL(p *appLinkProbes, slot *modalLinkProbe, currentURL string) modalLinkProbe {
	p.mu.Lock()
	defer p.mu.Unlock()
	if slot.url != "" && slot.url != strings.TrimSpace(currentURL) {
		*slot = modalLinkProbe{}
	}
	return *slot
}

func (a *app) addLinkProbeView() modalLinkProbe {
	p := a.linkProbes()
	return probeViewForURL(p, &p.add, a.formURL)
}

func (a *app) quickLinkProbeView() modalLinkProbe {
	p := a.linkProbes()
	return probeViewForURL(p, &p.quick, a.quickPlayURL)
}

func (a *app) quickLinkProbeSnapshot() modalLinkProbe {
	p := a.linkProbes()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.quick
}

func isExtensionlessHTTPURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && u.Host != "" && (strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")) && path.Ext(u.Path) == ""
}

func (a *app) applyRemoteLinkOutcome(rawURL string, out source.SniffOutcome, failurePrefix string) {
	if strings.TrimSpace(a.formURL) != strings.TrimSpace(rawURL) {
		a.setAddLinkProbe(modalLinkProbe{})
		return
	}
	if out.Kind == source.SniffOutcomeRejected {
		a.setAddLinkProbe(modalLinkProbe{})
		a.formError = failurePrefix + i18n.TranslateSniffDetail(a.settings.language, out.Detail)
		return
	}
	if out.Kind == source.SniffOutcomeSingleStream {
		a.formError = ""
	}
	a.setAddLinkProbe(modalLinkProbe{kind: out.Kind, detail: out.Detail, url: rawURL})
}

func (a *app) applySniffedLinkOutcome(rawURL string, out source.SniffOutcome, failurePrefix string) bool {
	if (out.Kind == source.SniffOutcomeRejected && out.StatusCode == 0) ||
		(out.Kind != source.SniffOutcomeSingleStream && out.Kind != source.SniffOutcomeRejected) {
		return false
	}
	if strings.TrimSpace(a.formURL) == strings.TrimSpace(rawURL) {
		a.applyRemoteLinkOutcome(rawURL, out, failurePrefix)
	}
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
	defer a.publishUI(changeModal | changeNotices)
	if !a.validateAddConfigHeaders() {
		return
	}
	ch, ok := a.smartSingleStreamChannel()
	if !ok {
		a.formError = i18n.T(a.settings.language, "请输入有效的直播流地址（请检查协议和端口）")
		return
	}
	if a.formProxyChoice == proxyChoiceDirect {
		ch[model.KeySourceDirectProxy] = "1"
	} else if pid := a.resolveNamedProxyChoice(a.formProxyChoice); pid != "" {
		ch[model.KeySourceProxyID] = pid
	}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
}

// saveSmartSingleStreamConfig stores the sniffed direct stream as a one-channel blank
// config, mirroring the "存为空白配置" conversion but with the clearer single-stream name.
func (a *app) saveSmartSingleStreamConfig() {
	defer a.publishUI(changeModal | changeCatalog | changeNotices)
	if a.addConfigSubmitBlocked() {
		return
	}
	if !a.validateAddConfigEPGURL() || !a.validateAddConfigHeaders() {
		return
	}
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
	prefix := tr("已添加单频道配置「")
	closing := playerClosingQuote(prefix)
	if strings.HasSuffix(prefix, "„") {
		closing = "“"
	}
	a.setNotice(prefix+cfg.DisplayTitle()+closing, false)
}

func (a *app) addProbeRequestFields() [6]string {
	return [6]string{a.formURL, a.formUA, a.formReferer, a.formHeaders, a.formProxyChoice, strconv.FormatBool(a.formFetchWithHeaders)}
}

func (a *app) detectRemoteLinkAsync() {
	defer a.publishUI(changeModal)
	if a.addConfigSubmitBlocked() || !a.validateAddConfigHeaders() {
		return
	}
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	raw := strings.TrimSpace(a.formURL)
	if !m3u.IsValidHTTPURL(raw) {
		a.formError = tr("请输入有效的 http:// 或 https:// 订阅地址")
		return
	}
	failurePrefix := tr("链接检测失败：")
	draft := &model.Config{Type: model.ConfigTypeRemote, RemoteURL: raw}
	a.applyFormOptionsToConfig(draft, true)
	sniffHeaders := a.withEffectiveRequestHeaders(draft).Headers
	client, clientErr := a.httpClientForConfig(draft)
	if clientErr != nil {
		a.formError = scrubModalErrorCredentials(clientErr.Error())
		return
	}
	sniffer := a.playlistSnifferForRequest(draft, raw, client)
	ctx, myGen, epoch := a.addConfigRequestContext(), a.addModalGen, a.storeEpoch.Load()
	requestFields, myProbe := a.addProbeRequestFields(), a.beginAddLinkProbe()
	a.formError = ""
	a.setAddLinkProbe(modalLinkProbe{checking: true, url: raw})
	go func() {
		out := sniffer.Sniff(ctx, raw, sniffHeaders, "")
		a.dispatchUI(changeModal, func() {
			if a.addModalGen != myGen || !a.addModalOpen || a.storeEpoch.Load() != epoch || !a.addLinkProbeOwnedBy(myProbe) {
				return
			}
			if requestFields != a.addProbeRequestFields() {
				a.invalidateAddLinkProbe()
				return
			}
			a.applyRemoteLinkOutcome(raw, out, failurePrefix)
		})
	}()
}

const configFormStackWidth float32 = 580

// Per-mount window-bound token styles.
func a9PrimaryTextStyle() s.Attr {
	return theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) })
}
func a9SecondaryTextStyle() s.Attr {
	return theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) })
}
func a9DescriptionTextStyle() s.Attr {
	return theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) })
}
func a9HeadingTextStyle() s.Attr {
	return theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextHeading) })
}
func a9ErrorTextStyle() s.Attr {
	return theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Error) })
}
func a9WarningTextStyle() s.Attr {
	return theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Warning) })
}
func a9RadiusStyle() s.Attr {
	return theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadius) })
}
func a9RadiusLGStyle() s.Attr {
	return theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadiusLG) })
}
func a9ContainerBgStyle() s.Attr {
	return theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgContainer) })
}
func a9BorderLineStyle() s.Attr {
	return theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BorderSecondary) })
}
func a9InfoFillBgStyle() s.Attr {
	return theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.InfoFillTertiary) })
}
func a9InfoBorderColorStyle() s.Attr {
	return theme.Style(func(tk *theme.Tokens) s.Attr { return s.BorderColor(tk.InfoBorder) })
}

// a9ClampedWidth fits a sheet's desired content width inside the window with a
// physical margin on each side, following the window as it resizes.
func a9ClampedWidth(w *windowSignals, desired, minimum, margin float32) s.Attr {
	return s.Width(func() s.Length {
		winW := w.size.Get().Width
		if winW <= 0 {
			return s.Px(desired)
		}
		return s.Px(min(desired, max(minimum, winW-margin)))
	})
}

func a9ModalWidth(w *windowSignals, desired float32) s.Attr {
	return a9ClampedWidth(w, desired, 320, 48)
}

// a9BodyMaxHeight caps a fallback sheet's scroll body inside a short window and
// leaves room for a pinned alert when one shows.
func a9BodyMaxHeight(w *windowSignals, base, frame, minV float32, alert func() bool) s.Attr {
	return s.MaxHeight(func() s.Length {
		winH := w.size.Get().Height
		h := base
		if winH > 0 && winH-frame < h {
			h = max(minV, winH-frame)
		}
		if alert != nil && alert() {
			h = max(float32(120), h-56)
		}
		return s.Px(h)
	})
}

func a9DividerLine() {
	ui.Box().Style(s.Width(s.Fill), s.Height(1), a9BorderLineStyle())
}

// configFormColumns renders a config form's core fields inside an outlined Lobe
// card followed by its display-switch section in one balanced column.
func configFormColumns(left, right func()) {
	ui.Column().Style(s.Width(s.Fill), s.Gap(14)).Children(func() {
		layout.Block(layout.BlockProps{Variant: layout.BlockOutlined}).
			Style(s.Width(s.Fill), a9RadiusLGStyle(), s.Padding(16, 18), s.Gap(12)).
			Children(left)
		ui.Column().Style(s.Width(s.Fill)).Children(right)
	})
}

// configFormFieldRow lays two fields in one row when the window has room and
// stacks them when it is narrow.
func configFormFieldRow(w *windowSignals, left, right func()) {
	ui.DynamicOn(func() bool {
		winW := w.size.Get().Width
		return winW > 0 && winW < configFormStackWidth
	}, func(stack bool) {
		if stack {
			ui.Column().Style(s.Width(s.Fill), s.Gap(10)).Children(func() {
				ui.Column().Style(s.Width(s.Fill)).Children(left)
				ui.Column().Style(s.Width(s.Fill)).Children(right)
			})
			return
		}
		ui.Row().Style(s.Width(s.Fill), s.Gap(10)).Children(func() {
			ui.Column().Style(s.Grow(1), s.MinWidth(s.Px(0))).Children(left)
			ui.Column().Style(s.Grow(1), s.MinWidth(s.Px(0))).Children(right)
		})
	})
}

// modalSetSignal commits one modal form signal to the add or edit draft and clears its error.
func modalSetSignal[T any](a *app, mode int, sig *ui.Signal[T], add, edit *T, addErr, editErr *string) {
	if mode == 2 {
		if edit != nil {
			*edit = sig.Peek()
		}
		a.clearFormError(editErr)
		return
	}
	if add != nil {
		*add = sig.Peek()
	}
	a.clearFormError(addErr)
}

func (a *app) cfgSetString(f *modalFormSignals, sig *ui.Signal[string], add, edit *string) {
	modalSetSignal(a, f.cfgMode.Peek(), sig, add, edit, &a.formError, &a.editCfgError)
}
func (a *app) cfgSetBool(f *modalFormSignals, sig *ui.Signal[bool], add, edit *bool) {
	modalSetSignal(a, f.cfgMode.Peek(), sig, add, edit, &a.formError, &a.editCfgError)
}
func (a *app) cfgSetFloat(f *modalFormSignals, sig *ui.Signal[float64], add, edit *float64) {
	modalSetSignal(a, f.cfgMode.Peek(), sig, add, edit, &a.formError, &a.editCfgError)
}
func (a *app) chSetString(f *modalFormSignals, sig *ui.Signal[string], add, edit *string) {
	modalSetSignal(a, f.chMode.Peek(), sig, add, edit, &a.channelFormError, &a.editChError)
}
func (a *app) addSetString(f *modalFormSignals, sig *ui.Signal[string], add *string) {
	if f.cfgMode.Peek() != 2 && add != nil {
		modalSetSignal(a, 1, sig, add, nil, &a.formError, nil)
	}
}
func (a *app) editSetString(f *modalFormSignals, sig *ui.Signal[string], edit *string) {
	if f.cfgMode.Peek() == 2 && edit != nil {
		modalSetSignal(a, 2, sig, nil, edit, nil, &a.editCfgError)
	}
}
func (a *app) chAddSetString(f *modalFormSignals, sig *ui.Signal[string], add *string) {
	if f.chMode.Peek() != 2 && add != nil {
		modalSetSignal(a, 1, sig, add, nil, &a.channelFormError, nil)
	}
}
func (a *app) chAddSetFloat(f *modalFormSignals, sig *ui.Signal[float64], add *float64) {
	if f.chMode.Peek() != 2 && add != nil {
		modalSetSignal(a, 1, sig, add, nil, &a.channelFormError, nil)
	}
}

func (a *app) clearFormError(err *string) {
	if err != nil && *err != "" {
		*err = ""
		a.publishUI(changeModal)
	}
}

// submitConfigForm runs the active Add / Edit Config form's submit action (Cmd/Ctrl+Enter
// and the form host's shortcut). Each tab keeps its own validation and busy handling.
func (a *app) submitConfigForm() {
	defer a.publishUI(changeModal)
	if a.duplicateConfigPromptOpen() {
		return
	}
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
		a.submitEditConfigPrimary()
	}
}

func (a *app) editConfigCanRefresh() bool {
	switch a.editCfgType {
	case model.ConfigTypeRemote, model.ConfigTypeXtream, model.ConfigTypeStalker, model.ConfigTypeMerge:
		return true
	default:
		return false
	}
}

func (a *app) submitEditConfigPrimary() {
	canRefresh := a.editConfigCanRefresh()
	if !canRefresh || a.busyMessage == "" {
		a.saveEditedConfigWithRefresh(canRefresh)
	}
}

// submitChannelModalForm runs the active Add Channel tab's submit action (Cmd/Ctrl+Enter).
// The "from favorites" tab adds on the row button, so Enter does nothing there.
func (a *app) submitChannelModalForm() {
	defer a.publishUI(changeModal)
	if !a.channelModalOpen || a.channelModalBusy || a.addChannelModalWriteInFlight() {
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

func (a *app) resetConfigFormTransientState() {
	if v, ok := duplicateConfigPrompts.Load(a); ok {
		prompt := v.(*duplicateConfigPrompt)
		prompt.mu.Lock()
		prompt.open = false
		prompt.kind, prompt.fingerprint, prompt.title, prompt.approved = "", "", "", ""
		prompt.skipDetect = false
		prompt.mu.Unlock()
	}

	if v, ok := appLinkProbesByApp.Load(a); ok {
		probes := v.(*appLinkProbes)
		probes.mu.Lock()
		if probes.addCancel != nil {
			probes.addCancel()
			probes.addCtx, probes.addCancel = nil, nil
		}
		probes.add = modalLinkProbe{}
		// A closed form owns neither a probe nor a submit: whatever callback is still in
		// flight is stale from here on (BUG-018).
		probes.addProbeSeq++
		probes.addSubmitSeq = 0
		probes.mu.Unlock()
	}
	a.clearEditConfigOrigin()
	a.clearEditConfigSaving()
	a.clearModalWrites(modalWriteEditConfig)
	addConfigDeepLinkBaselines.Delete(a)
	editConfigFormBaselines.Delete(a)
}

type configFormDraftSnapshot struct {
	tab                int
	cfgID              string
	title, url, paste  string
	username, password string
	mac, epgURL        string
	ua, referer, hdrs  string
	proxy              string
	refreshMins        float64
	autoRefresh        bool
	noPreview          bool
	autoRefreshPreview bool
	hideDelay          bool
	hideBuiltinLogo    bool
	hideGroup          bool
	fetchWithHeaders   bool
	mergeSelectedIDs   string
}

type configFormBaselineEntry struct {
	gen  uint64
	snap configFormDraftSnapshot
}

var (
	addConfigDeepLinkBaselines sync.Map // *app -> configFormBaselineEntry
	editConfigFormBaselines    sync.Map // *app -> configFormBaselineEntry
)

func (a *app) currentAddConfigDraftSnapshot() configFormDraftSnapshot {
	return configFormDraftSnapshot{
		tab: a.addTabIndex, title: strings.TrimSpace(a.formTitle), url: strings.TrimSpace(a.formURL),
		paste: strings.TrimSpace(a.formPasteText), username: strings.TrimSpace(a.formUsername),
		password: strings.TrimSpace(a.formPassword), mac: strings.TrimSpace(a.formMAC),
		epgURL: strings.TrimSpace(a.formEPGURL), ua: strings.TrimSpace(a.formUA),
		referer: strings.TrimSpace(a.formReferer), hdrs: strings.TrimSpace(a.formHeaders),
		proxy: strings.TrimSpace(a.formProxyChoice), autoRefresh: a.formAutoRefresh,
		refreshMins: a.formRefreshMins, noPreview: a.formNoPreview,
		autoRefreshPreview: a.formAutoRefreshPreview, hideDelay: a.formHideDelay,
		hideBuiltinLogo: a.formHideBuiltinLogo, hideGroup: a.formHideGroup,
		fetchWithHeaders: a.formFetchWithHeaders, mergeSelectedIDs: strings.Join(a.mergeSelectedIDs, "\x00"),
	}
}

func (a *app) currentEditConfigDraftSnapshot() configFormDraftSnapshot {
	return configFormDraftSnapshot{
		cfgID: strings.TrimSpace(a.editCfgID), title: strings.TrimSpace(a.editCfgTitle),
		url: strings.TrimSpace(a.editCfgURL), username: strings.TrimSpace(a.editCfgUsername),
		password: strings.TrimSpace(a.editCfgPassword), epgURL: strings.TrimSpace(a.editCfgEPGURL),
		ua: strings.TrimSpace(a.editCfgUA), referer: strings.TrimSpace(a.editCfgReferer),
		hdrs: strings.TrimSpace(a.editCfgHeaders), proxy: strings.TrimSpace(a.editCfgProxyID),
		refreshMins: a.editCfgRefreshMins, autoRefresh: a.editCfgAutoRefresh,
		autoRefreshPreview: a.editCfgAutoRefreshPreview, noPreview: a.editCfgNoPreview,
		hideDelay: a.editCfgHideDelay, hideBuiltinLogo: a.editCfgHideBuiltinLogo,
		hideGroup: a.editCfgHideGroup, fetchWithHeaders: a.editCfgFetchWithHeaders,
		mergeSelectedIDs: strings.Join(a.editCfgMergeSelectedIDs, "\x00"),
	}
}

func (a *app) recordAddConfigDeepLinkBaseline() {
	if a != nil && a.addModalOpen {
		addConfigDeepLinkBaselines.Store(a, configFormBaselineEntry{gen: a.addModalGen, snap: a.currentAddConfigDraftSnapshot()})
	}
}

func (a *app) recordEditConfigBaseline() {
	if a != nil && a.editCfgModalOpen {
		editConfigFormBaselines.Store(a, configFormBaselineEntry{gen: a.addModalGen, snap: a.currentEditConfigDraftSnapshot()})
	}
}

func (a *app) hasUnsavedEditConfigDraft() bool {
	if a == nil || !a.editCfgModalOpen {
		return false
	}
	if v, ok := editConfigFormBaselines.Load(a); ok {
		if base := v.(configFormBaselineEntry); base.gen == a.addModalGen {
			return a.currentEditConfigDraftSnapshot() != base.snap
		}
	}
	return false
}

func (a *app) hasUnsavedAddConfigDraft() bool {
	if a == nil || !a.addModalOpen {
		return false
	}
	if a.addModalBusy {
		return true
	}
	cur := a.currentAddConfigDraftSnapshot()
	if v, ok := addConfigDeepLinkBaselines.Load(a); ok {
		if base := v.(configFormBaselineEntry); base.gen == a.addModalGen {
			return cur != base.snap
		}
	}
	def := configFormDraftSnapshot{
		tab:         cur.tab,
		autoRefresh: true,
		refreshMins: model.DefaultRefreshIntervalMinutes,
		noPreview:   cur.tab == 5,
	}
	return cur != def
}

// focusExistingConfigForm preserves an open form when another window hands off a URL.
func (a *app) focusExistingConfigForm() bool {
	if !a.addModalOpen && !a.editCfgModalOpen {
		return false
	}
	if a.hasConfigFormWindow() {
		a.openConfigFormWindow(a.locText(configFormTitleKeyForApp(a, "")))
	} else {
		a.focusMainWindow()
	}
	return true
}

func (a *app) openAddConfigModal(tab int) {
	defer a.publishUI(changeModal)
	defer a.bumpConfigFormRev()
	a.addModalGen++
	a.resetConfigFormTransientState()
	a.addModalOpen, a.editCfgModalOpen, a.addModalBusy = true, false, false
	a.addTabIndex = tab
	a.formTitle, a.formURL, a.formUA, a.formReferer, a.formHeaders = "", "", "", "", ""
	a.formEPGURL, a.formPasteText, a.formUsername, a.formPassword, a.formMAC = "", "", "", "", ""
	a.formAutoRefresh, a.formRefreshMins, a.formNoPreview = true, model.DefaultRefreshIntervalMinutes, tab == 5
	a.formAutoRefreshPreview, a.formHideDelay, a.formHideBuiltinLogo, a.formHideGroup = false, false, false, false
	a.formFetchWithHeaders, a.formProxyChoice = false, ""
	a.formAdvancedOpen = a.settings.addConfigAdvancedExpanded
	a.mergeSelectedIDs, a.mergeSearchQuery, a.formError = nil, "", ""
	if a.hasConfigFormWindow() {
		a.openConfigFormWindow(addConfigFormTitle(a.settings.language, tab))
	}
}

func (a *app) closeAddConfigModal() {
	defer a.publishUI(changeModal)
	defer a.bumpConfigFormRev()
	a.addModalOpen = false
	a.addModalBusy = false
	a.addModalGen++
	a.resetConfigFormTransientState()
	if !a.editCfgModalOpen {
		a.closeConfigFormWindow()
	}
}

func (a *app) closeEditConfigModal() {
	defer a.publishUI(changeModal)
	defer a.bumpConfigFormRev()
	a.editCfgModalOpen = false
	a.resetConfigFormTransientState()
	if !a.addModalOpen {
		a.closeConfigFormWindow()
	}
}

func splitStandardHeaders(h map[string]string) (ua, ref, rest string) {
	if len(h) == 0 {
		return "", "", ""
	}
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	// Sorted application mirrors source.ApplyHeaders, so case-insensitive
	// duplicates resolve to the same winner the wire request uses.
	sort.Strings(keys)
	other := make(map[string]string, len(h))
	var uaKey, refKey string
	for _, k := range keys {
		switch {
		case strings.EqualFold(k, "User-Agent"):
			ua, uaKey = h[k], k
		case strings.EqualFold(k, "Referer"):
			ref, refKey = h[k], k
		default:
			other[k] = h[k]
		}
	}
	// An explicit empty value is an RFC 9110 clear, not a value the dedicated
	// form field can represent. Keep it in the advanced textarea so saving the
	// form round-trips the clear instead of silently dropping it.
	if uaKey != "" && strings.TrimSpace(ua) == "" {
		other[uaKey] = ua
	}
	if refKey != "" && strings.TrimSpace(ref) == "" {
		other[refKey] = ref
	}
	return ua, ref, formatHeadersString(other)
}

func validCustomHeaderLines(raw string, allowEquals bool) bool {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	for _, line := range strings.Split(raw, "\n") {
		line = strings.Trim(line, " \t")
		if line == "" {
			continue
		}
		delimiters := ":"
		if allowEquals {
			delimiters += "="
		}
		i := strings.IndexAny(line, delimiters)
		if i < 0 {
			return false
		}
		name := strings.Trim(line[:i], " \t")
		val := strings.Trim(line[i+1:], " \t")
		if !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidHeaderFieldValue(val) {
			return false
		}
		if line[i] == ':' {
			if strings.EqualFold(name, "Host") {
				if allowEquals {
					if !source.IsValidHostHeaderValue(val) {
						return false
					}
				} else if val != "" && !source.IsValidHostHeaderValue(val) {
					return false
				}
			}
			continue
		}
		for k, v := range source.ParseCustomHeaders(line) {
			if strings.EqualFold(k, "Host") && !source.IsValidHostHeaderValue(v) {
				return false
			}
		}
	}
	return true
}

func (a *app) validateAddConfigHeaders() bool {
	if validCustomHeaderLines(a.formHeaders, true) {
		return true
	}
	a.formError = a.locText("自定义请求头 (每行 Key: Value)")
	a.formAdvancedOpen = true
	return false
}

// validateChannelFormExtras checks the optional header and proxy fields shared
// by the Add Channel and Edit Channel forms, returning a localized error or "".
func (a *app) validateChannelFormExtras(headers, httpProxy, socks5Proxy string) string {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	if !validCustomHeaderLines(headers, false) {
		return tr("自定义请求头 (每行 Key: Value)")
	}
	if hp := strings.TrimSpace(httpProxy); hp != "" {
		if _, err := source.ParseProxyURL("HTTP", hp); err != nil {
			return tr("代理配置无效：") + err.Error()
		}
	}
	if s5 := strings.TrimSpace(socks5Proxy); s5 != "" {
		if _, err := source.ParseProxyURL("SOCKS5", s5); err != nil {
			return tr("代理配置无效：") + err.Error()
		}
	}
	return ""
}

// validateChannelFormGroup checks a channel form's group name and returns the
// trimmed value to store. Blank and the uncategorized default are allowed; any
// other name must pass the category-name rules. The raw value is validated so
// an embedded newline or carriage return is rejected instead of trimmed away.
func (a *app) validateChannelFormGroup(raw string) (string, string) {
	group := strings.TrimSpace(raw)
	if group == "" || group == model.DefaultUncategorizedGroup {
		return group, ""
	}
	if err := validateNewCategoryName(raw); err != nil {
		return "", categoryMutationErrorText(a.settings.language, err)
	}
	return group, ""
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
	defer a.publishUI(changeModal)
	defer a.bumpConfigFormRev()
	if cfg == nil {
		return
	}
	a.addModalGen++
	a.addModalBusy = false
	a.resetConfigFormTransientState()
	// Capture the metadata the form loads before any field is edited: the save below may only
	// overwrite a column that still holds this value (or the value it writes), so a restore
	// that changed the title while the form was open is reported instead of reverted.
	a.setEditConfigOrigin(cfg)
	a.editCfgModalOpen = true
	a.editCfgID = cfg.ID
	a.loadEditConfigFields(cfg)
	a.recordEditConfigBaseline()
	a.addModalOpen = false
	a.editCfgError = ""
	if a.hasConfigFormWindow() {
		a.openConfigFormWindow(i18n.T(a.settings.language, "修改配置"))
	}
}

func (a *app) loadEditConfigFields(cfg *model.Config) {
	defer a.publishUI(changeModal)
	defer a.bumpConfigFormRev()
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
		if strings.TrimSpace(h[k]) == "" {
			// Keep an explicit clear visible as "Name:" so the textarea round-trip
			// preserves it instead of producing a blank line the parser drops.
			parts = append(parts, k+":")
			continue
		}
		parts = append(parts, k+": "+h[k])
	}
	return strings.Join(parts, "\n")
}

// buildProxySelectOptions builds ID-keyed SelectOptions for proxy pickers, disambiguating
// duplicate display names with their host:port so every named proxy remains uniquely selectable.
// proxies and lang come from the window's reactive signals at the call site, so a
// rename/delete or a language switch refreshes an already-open picker instead of
// freezing its first options.
func buildProxySelectOptions(proxies []model.UserProxy, lang i18n.Lang) []field.SelectOption {
	nameCount := make(map[string]int, len(proxies))
	for _, p := range proxies {
		nameCount[p.DisplayName()]++
	}
	opts := make([]field.SelectOption, 0, len(proxies)+2)
	opts = append(opts,
		field.SelectOption{Value: "", Label: i18n.TForLang(lang, "跟随全局代理")},
		field.SelectOption{Value: proxyChoiceDirect, Label: i18n.TForLang(lang, "直连（不使用代理）")},
	)
	for _, p := range proxies {
		lbl := p.DisplayName()
		if nameCount[lbl] > 1 {
			lbl = fmt.Sprintf("%s (%s:%s)", lbl, p.Host, p.Port)
		}
		opts = append(opts, field.SelectOption{Value: p.ID, Label: lbl})
	}
	return opts
}

func (a *app) openAddChannelModal(cfgID string) { a.openAddChannelModalTab(cfgID, 0) }

func (a *app) openAddChannelModalTab(cfgID string, tab int) {
	defer a.publishUI(changeModal)
	defer a.bumpChannelFormRev()
	a.channelModalGen++
	a.clearModalWrites(modalWriteAddChannel)
	a.channelModalOpen, a.channelModalBusy = true, false
	a.channelModalCfgID, a.channelModalTab = cfgID, tab
	a.chFormURL, a.chFormName, a.chFormGroup, a.chFormTvgID, a.chFormTvgName, a.chFormLogo = "", "", "", "", "", ""
	a.chFormUA, a.chFormReferer, a.chFormHeaders, a.chFormCatchup, a.chFormCatchupSource = "", "", "", "", ""
	a.chFormHTTPProxy, a.chFormSOCKS5Proxy, a.chFormBatchText = "", "", ""
	a.chFusionVideoURL, a.chFusionAudioURL, a.channelFormError = "", "", ""
	a.chFusionVideoDelay, a.chFusionAudioDelay = 0, 0
}

func (a *app) closeAddChannelModal() {
	defer a.publishUI(changeModal)
	defer a.bumpChannelFormRev()
	a.channelModalOpen = false
	a.channelModalBusy = false
	a.channelModalGen++
	a.clearModalWrites(modalWriteAddChannel)
}

// lanPendingReleases stores the per-upload reservation release callback returned by
// source.StartLANUploadServerWithRelease, keyed by its unique PreparedConfigSave pointer.
// LoadAndDelete guarantees each reservation is released at most once on confirm, discard,
// stale-session cleanup, or server shutdown without modifying main.go's struct layout.
var lanPendingReleases sync.Map // *store.PreparedConfigSave -> func()

func registerLANPendingRelease(prepared *store.PreparedConfigSave, release func()) {
	if prepared == nil || release == nil {
		return
	}
	lanPendingReleases.Store(prepared, release)
}

func releaseLANPendingPrepared(prepared *store.PreparedConfigSave) {
	if prepared == nil {
		return
	}
	if v, ok := lanPendingReleases.LoadAndDelete(prepared); ok {
		if fn, ok := v.(func()); ok && fn != nil {
			fn()
		}
	}
}

func (a *app) clearLANPendingQueue() {
	for _, item := range a.lanPendingQueue {
		releaseLANPendingPrepared(item.prepared)
	}
	a.lanPendingQueue = nil
}

func (a *app) syncLANPendingHead() {
	for len(a.lanPendingQueue) > 0 && a.lanPendingQueue[0].session != a.lanSessionID {
		releaseLANPendingPrepared(a.lanPendingQueue[0].prepared)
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
	defer a.publishUI(changeModal)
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
	a.clearLANPendingQueue()
	a.syncLANPendingHead()

	srv, err := source.StartLANUploadServerWithRelease("", func(title string, raw []byte, release func()) error {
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
		ran := a.dispatchSync(func() {
			if a.lanSessionID != mySession || !a.lanModalOpen {
				checkErr = errors.New(i18n.T(lang, "上传窗口已关闭，上传已取消"))
				return
			}
			if len(a.lanPendingQueue) >= maxPendingLANUploads {
				checkErr = errors.New(i18n.T(lang, "待确认队列已满，请先在桌面端确认或忽略后再上传"))
				return
			}
			registerLANPendingRelease(prepared, release)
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
			a.publishUI(changeModal)
		})
		if !ran {
			return errors.New(i18n.T(lang, "上传窗口已关闭，上传已取消"))
		}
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
	defer a.publishUI(changeModal | changeCatalog | changeNotices)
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
	// A restore's commit→reload gap (storeRestorePending) leaves storeRestoreMu
	// available, so an unguarded confirm here would write the stale pre-restore
	// catalog over the restored rows. Keep the queue item and its reservation
	// attached so the user can confirm again once the restore has reloaded.
	if a.storeRestorePending.Load() {
		a.lanError = tr("正在导入...")
		a.noticeChannelStoreWriteRefusal(errStoreRestorePending)
		return
	}
	a.lanConfirmBusy = true
	a.lanError = ""
	epoch := a.storeEpoch.Load()
	refuseRestore := func() {
		if a.lanSessionID != mySession || a.lanConfirmGen != myConfirmGen {
			return
		}
		a.lanConfirmBusy = false
		a.syncLANPendingHead()
		a.lanError = tr("正在导入...")
		a.noticeChannelStoreWriteRefusal(errStoreRestorePending)
	}
	onOK := func(saved *model.Config) {
		if a.lanSessionID != mySession || a.lanConfirmGen != myConfirmGen {
			releaseLANPendingPrepared(prepared)
			return
		}
		if a.storeEpoch.Load() != epoch {
			refuseRestore()
			return
		}
		a.lanConfirmBusy = false
		if len(a.lanPendingQueue) > 0 && a.lanPendingQueue[0].prepared == prepared {
			a.lanPendingQueue = a.lanPendingQueue[1:]
		}
		releaseLANPendingPrepared(prepared)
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
		if errors.Is(saveErr, errStoreRestorePending) {
			refuseRestore()
			return
		}
		a.lanConfirmBusy = false
		a.syncLANPendingHead()
		a.lanError = tr("导入保存失败：") + saveErr.Error()
		a.setNotice(a.lanError, true)
	}
	if !a.hasDispatcher() {
		if a.store != nil {
			finish, err := a.beginUIStoreBarrier("")
			if err != nil {
				if a.storeRestorePending.Load() {
					refuseRestore()
				} else {
					onErr(err)
				}
				return
			}
			defer finish()
			// Re-read the flag under the restore read lock: a restore that
			// committed just before admission is visible here.
			if a.storeRestorePending.Load() || a.storeEpoch.Load() != epoch {
				refuseRestore()
				return
			}
			prepared.AutoAssignSeq = true
			prepared.Config.Selected = false
			prepared.Config.ProxyID = a.resolveNamedProxyChoice(prepared.Config.ProxyID)
			if err := a.store.SavePreparedConfigWithDeps(prepared, nil); err != nil {
				if errors.Is(err, errStoreRestorePending) {
					refuseRestore()
					return
				}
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
	if a.store == nil {
		if a.findConfigByID(prepared.Config.ID) == nil {
			prepared.Config.Seq = a.nextConfigSeq()
		}
		a.applyCommittedNewConfig(prepared.Config, false)
		onOK(prepared.Config)
		return
	}
	prepared.AutoAssignSeq = true
	prepared.Config.Selected = false
	prepared.Config.ProxyID = a.resolveNamedProxyChoice(prepared.Config.ProxyID)
	st := a.store
	beforeWrite := a.testBeforeStoreWrite
	if !a.beginStoreWrite() {
		onErr(errors.New(tr("应用正在退出")))
		return
	}
	go func() {
		var saveErr error
		var restoreRefused bool
		func() {
			defer a.endStoreWrite()
			a.storeRestoreMu.RLock()
			defer a.storeRestoreMu.RUnlock()
			// The restore sets storeRestorePending before taking the write lock
			// and bumps the epoch under it, so this under-lock check either sees
			// the gap or excludes the commit entirely.
			if a.storeEpoch.Load() != epoch {
				restoreRefused = true
				return
			}
			// The hook runs under the read lock, like the SQLite write it stands
			// in for: a restore still in its gap has published the pending flag
			// before waiting for the write lock, while a committed restore is
			// already visible as the epoch mismatch above.
			if beforeWrite != nil {
				beforeWrite()
			}
			if a.storeRestorePending.Load() {
				restoreRefused = true
				return
			}
			saveErr = st.SavePreparedConfigWithDeps(prepared, nil)
		}()
		a.dispatchUI(changeModal|changeCatalog|changeNotices, func() {
			if restoreRefused || errors.Is(saveErr, errStoreRestorePending) ||
				a.storeEpoch.Load() != epoch {
				refuseRestore()
				return
			}
			if saveErr != nil {
				onErr(saveErr)
				return
			}
			// SQLite already committed this config in the current store epoch:
			// publish it into a.configs independently of the LAN modal session
			// token, which only gates modal UI updates inside onOK.
			a.applyCommittedNewConfig(prepared.Config, false)
			onOK(prepared.Config)
		})
	}()
}

func (a *app) discardPendingLANUpload() {
	defer a.publishUI(changeModal | changeNotices)
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	if a.lanConfirmBusy {
		return
	}
	if len(a.lanPendingQueue) > 0 {
		item := a.lanPendingQueue[0]
		a.lanPendingQueue = a.lanPendingQueue[1:]
		releaseLANPendingPrepared(item.prepared)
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
	defer a.publishUI(changeModal)
	a.lanSessionID++
	a.lanConfirmGen++
	a.lanModalOpen = false
	a.lanConfirmBusy = false
	a.clearLANPendingQueue()
	a.syncLANPendingHead()
	srv := a.lanServer
	a.lanServer = nil
	a.lanURL = ""
	if srv != nil {
		// Close off the UI thread, but track it on shutdownTaskWG so app.shutdown()
		// joins the close even when Main window teardown detached a.lanServer first.
		a.trackLANUploadServerClose(srv)
	}
}

func (a *app) openScanModal() {
	defer a.publishUI(changeScan)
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

type configDeleteTarget struct {
	id            string
	epoch, memRev uint64
	rev           int64
}

func (a *app) captureConfigDeleteTarget(cfg *model.Config) configDeleteTarget {
	return configDeleteTarget{id: cfg.ID, epoch: a.storeEpoch.Load(), memRev: a.configRevs[cfg.ID], rev: cfg.Rev}
}

func (a *app) captureConfigDeleteTargets(ids []string) []configDeleteTarget {
	targets := make([]configDeleteTarget, 0, len(ids))
	for _, id := range ids {
		if cfg := a.findConfigByID(id); cfg != nil {
			targets = append(targets, a.captureConfigDeleteTarget(cfg))
		}
	}
	return targets
}

func (a *app) configDeleteTargetCurrent(target configDeleteTarget) bool {
	cfg := a.findConfigByID(target.id)
	return cfg != nil && a.storeEpoch.Load() == target.epoch &&
		a.configRevs[target.id] == target.memRev && cfg.Rev == target.rev
}

func (a *app) confirmConfigDelete(target configDeleteTarget) error {
	finish, err := a.beginUIStoreBarrier("")
	if err != nil {
		if err.Error() == a.locText("正在导入...") {
			return store.ErrConfigConflict
		}
		a.setNotice(a.locText("删除配置失败：")+err.Error(), true)
		return err
	}
	defer finish()
	if !a.configDeleteTargetCurrent(target) {
		return store.ErrConfigConflict
	}
	if a.store != nil {
		if rev, err := a.store.GetConfigRev(target.id); err != nil || rev != target.rev {
			return store.ErrConfigConflict
		}
		if a.testBeforeStoreWrite != nil {
			a.testBeforeStoreWrite()
		}
	}
	return a.deleteConfig(target.id)
}

func (a *app) requestDeleteConfig(cfg *model.Config) {
	defer a.publishUI(changeModal)
	if cfg == nil {
		return
	}
	a.deleteConfirmTarget = a.captureConfigDeleteTarget(cfg)
	a.deleteConfirmCfgTitle = cfg.DisplayTitle()
	a.deleteConfirmOpen = true
}

type favoriteEditSnapshotState struct {
	source model.Favorite
	rows   []model.Favorite
}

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
		if st.rows[i].Key == key {
			cp := st.rows[i]
			cp.Channel = st.rows[i].Channel.Clone()
			return &cp
		}
	}
	return nil
}

func (a *app) clearFavoriteEditSnapshot() {
	favoriteEditSnapMu.Lock()
	delete(favoriteEditSnaps, a)
	favoriteEditSnapMu.Unlock()
}

func cloneFavoriteRow(f model.Favorite) model.Favorite {
	return model.Favorite{Key: f.Key, Channel: f.Channel.Clone(), Seq: f.Seq, CreatedAt: f.CreatedAt}
}

func (a *app) snapshotFavoriteForEdit(favKey string) {
	for i := range a.favorites {
		if a.favorites[i].Key != favKey {
			continue
		}
		rows := make([]model.Favorite, len(a.favorites))
		for j := range a.favorites {
			rows[j] = cloneFavoriteRow(a.favorites[j])
		}
		a.setFavoriteEditSnapshot(cloneFavoriteRow(a.favorites[i]), rows)
		return
	}
	a.clearFavoriteEditSnapshot()
}

func (a *app) saveFavoriteChecked(origKey string, expected, updated model.Favorite) error {
	var destExpected *model.Favorite
	if updated.Key != "" && updated.Key != expected.Key {
		destExpected = a.favoriteEditDestinationSnapshot(updated.Key)
	}
	_, err := a.store.MergeOrUpdateFavoriteChecked(origKey, expected, updated, destExpected)
	return err
}

var (
	editConfigOriginMu sync.Mutex
	editConfigOrigins  = map[*app]model.Config{}
)

func cloneConfigMetadataSnapshot(cfg *model.Config) model.Config {
	cp := *cfg
	cp.Headers = maps.Clone(cfg.Headers)
	cp.MetaData = maps.Clone(cfg.MetaData)
	cp.MergeSourceIDs = slices.Clone(cfg.MergeSourceIDs)
	cp.Channels, cp.CategoryList, cp.BanCategoryList = nil, nil, nil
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

var (
	editConfigSavingMu sync.Mutex
	editConfigSavings  = map[*app]editConfigSavingState{}
)

type editConfigSavingState struct {
	active bool
	gen    uint64
	id     string
}

func (a *app) beginEditConfigSave(id string) bool {
	editConfigSavingMu.Lock()
	defer editConfigSavingMu.Unlock()
	if cur, ok := editConfigSavings[a]; ok && cur.active && cur.id == id {
		return false
	}
	editConfigSavings[a] = editConfigSavingState{active: true, gen: a.addModalGen, id: id}
	a.editCfgSaving = true
	return true
}

func (a *app) releaseEditConfigSave(gen uint64, id string) bool {
	editConfigSavingMu.Lock()
	defer editConfigSavingMu.Unlock()
	cur, ok := editConfigSavings[a]
	if !ok || !cur.active || cur.gen != gen || cur.id != id {
		return false
	}
	delete(editConfigSavings, a)
	a.editCfgSaving = false
	return true
}

func (a *app) editConfigSaveOwnedBy(gen uint64) bool {
	if a.modalWriteInFlight(modalWriteEditConfig, gen) {
		return true
	}
	editConfigSavingMu.Lock()
	defer editConfigSavingMu.Unlock()
	cur, ok := editConfigSavings[a]
	return ok && cur.active && cur.gen == gen
}

func (a *app) clearEditConfigSaving() {
	editConfigSavingMu.Lock()
	delete(editConfigSavings, a)
	a.editCfgSaving = false
	editConfigSavingMu.Unlock()
}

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

func (a *app) clearEditChannelModalGen() {
	editChModalGenMu.Lock()
	delete(editChModalGens, a)
	editChModalGenMu.Unlock()
}

type modalWriteKey struct {
	app  *app
	slot modalWriteSlot
}

type modalWriteSlot int

const (
	modalWriteEditChannel modalWriteSlot = iota
	modalWriteAddChannel
	modalWriteEditConfig
)

type modalWriteState struct {
	gen  uint64
	id   string
	stop func() bool
}

var (
	modalWritesMu sync.Mutex
	modalWrites   = map[modalWriteKey]*modalWriteState{}
)

func (a *app) beginModalWrite(slot modalWriteSlot, gen uint64) bool {
	key := modalWriteKey{app: a, slot: slot}
	modalWritesMu.Lock()
	defer modalWritesMu.Unlock()
	if modalWrites[key] != nil {
		return false
	}
	state := &modalWriteState{gen: gen}
	modalWrites[key] = state
	state.stop = context.AfterFunc(a.baseContext(), func() {
		modalWritesMu.Lock()
		if modalWrites[key] == state {
			delete(modalWrites, key)
		}
		modalWritesMu.Unlock()
	})
	return true
}

func (a *app) endModalWrite(slot modalWriteSlot, gen uint64) {
	key := modalWriteKey{app: a, slot: slot}
	modalWritesMu.Lock()
	if state := modalWrites[key]; state != nil && state.gen == gen {
		delete(modalWrites, key)
		state.stop()
	}
	modalWritesMu.Unlock()
}

func (a *app) beginModalWriteForConfig(id string, gen uint64) bool {
	if !a.beginModalWrite(modalWriteEditConfig, gen) {
		return false
	}
	modalWritesMu.Lock()
	if state := modalWrites[modalWriteKey{app: a, slot: modalWriteEditConfig}]; state != nil && state.gen == gen {
		state.id = id
	}
	modalWritesMu.Unlock()
	return true
}

func (a *app) editConfigSaveInFlightFor(id string) bool {
	editConfigSavingMu.Lock()
	cur, ok := editConfigSavings[a]
	saving := ok && cur.active && cur.id == id
	editConfigSavingMu.Unlock()
	if saving {
		return true
	}
	modalWritesMu.Lock()
	defer modalWritesMu.Unlock()
	state := modalWrites[modalWriteKey{app: a, slot: modalWriteEditConfig}]
	return state != nil && (state.id == "" || state.id == id)
}

func (a *app) clearModalWrites(slot modalWriteSlot) {
	key := modalWriteKey{app: a, slot: slot}
	modalWritesMu.Lock()
	if state := modalWrites[key]; state != nil {
		delete(modalWrites, key)
		state.stop()
	}
	modalWritesMu.Unlock()
}

func (a *app) modalWriteInFlight(slot modalWriteSlot, gen uint64) bool {
	modalWritesMu.Lock()
	defer modalWritesMu.Unlock()
	state := modalWrites[modalWriteKey{app: a, slot: slot}]
	return state != nil && state.gen == gen
}

func (a *app) editChannelModalWriteInFlight() bool {
	return a.modalWriteInFlight(modalWriteEditChannel, a.editChannelModalGen())
}

// modalStoreRestoreRefusal reports an explicit backup-restore refusal on an open draft form.
func (a *app) modalStoreRestoreRefusal(lang string, formErr *string, formCurrent bool) {
	if formCurrent && formErr != nil {
		*formErr = i18n.T(lang, "正在导入...")
	}
	a.noticeChannelStoreWriteRefusal(errStoreRestorePending)
}

func (a *app) runGuardedModalWrite(
	slot modalWriteSlot, cfgID string, gen uint64, formErr *string, checkPending bool,
	isCurrent func() bool, work func(*store.Store, string) error, onDone func(lang string, formCurrent bool, err error),
) bool {
	lang := a.settings.language
	if checkPending && a.storeRestorePending.Load() {
		if formErr != nil {
			*formErr = i18n.T(lang, "正在导入...")
		}
		return false
	}
	admitted := false
	if slot == modalWriteEditConfig && cfgID != "" {
		admitted = a.beginModalWriteForConfig(cfgID, gen)
	} else {
		admitted = a.beginModalWrite(slot, gen)
	}
	if !admitted {
		return false
	}
	if formErr != nil {
		*formErr = ""
	}
	st, epoch, beforeWrite := a.store, a.storeEpoch.Load(), a.testBeforeStoreWrite
	if !a.beginStoreWrite() {
		a.endModalWrite(slot, gen)
		if formErr != nil {
			*formErr = i18n.T(lang, "应用正在退出")
		}
		return false
	}
	go func() {
		var err error
		var restoreRefused bool
		func() {
			defer a.endStoreWrite()
			a.storeRestoreMu.RLock()
			defer a.storeRestoreMu.RUnlock()
			if a.storeEpoch.Load() != epoch {
				return
			}
			if beforeWrite != nil {
				beforeWrite()
			}
			if a.storeRestorePending.Load() {
				restoreRefused = true
				return
			}
			err = work(st, lang)
		}()
		a.dispatchUI(changeModal|changeCatalog|changeNotices, func() {
			a.endModalWrite(slot, gen)
			formCurrent := isCurrent()
			if restoreRefused {
				a.modalStoreRestoreRefusal(lang, formErr, formCurrent)
				return
			}
			if a.storeEpoch.Load() != epoch || a.storeRestorePending.Load() {
				return
			}
			onDone(lang, formCurrent, err)
		})
	}()
	return true
}

func (a *app) formatFavoriteSaveError(lang string, err error) string {
	switch {
	case errors.Is(err, store.ErrFavoriteNotFound):
		return i18n.T(lang, "目标收藏频道不存在或已被取消收藏")
	case errors.Is(err, store.ErrFavoriteConflict):
		return i18n.T(lang, "保存失败：") + store.ErrFavoriteConflict.Error()
	default:
		return i18n.T(lang, "保存失败：") + err.Error()
	}
}

func (a *app) saveFavoriteCheckedAsync(origKey string, expected, updated model.Favorite, editGen uint64) {
	var destExpected *model.Favorite
	if updated.Key != "" && updated.Key != expected.Key {
		destExpected = a.favoriteEditDestinationSnapshot(updated.Key)
	}
	a.editChError = ""
	a.runGuardedModalWrite(modalWriteEditChannel, "", editGen, &a.editChError, false,
		func() bool {
			return a.editChModalOpen && a.editChOrigKey == origKey && a.editChannelModalGen() == editGen
		},
		func(st *store.Store, _ string) error {
			_, err := st.MergeOrUpdateFavoriteChecked(origKey, expected, updated, destExpected)
			if err == nil {
				preserveRenamedChannelCalibration(st, "", expected.Channel, updated.Channel)
			}
			return err
		},
		func(lang string, formCurrent bool, err error) {
			if err == nil {
				a.applyRenamedChannelSideEffects("", expected.Channel, updated.Channel, false)
			}
			if !formCurrent {
				if err == nil {
					_ = a.reloadFavoritesFromStore()
				}
				return
			}
			_ = a.reloadFavoritesFromStore()
			if err != nil {
				a.editChError = a.formatFavoriteSaveError(lang, err)
				return
			}
			a.favSelectedID = updated.Key
			a.editChModalOpen = false
			a.clearFavoriteEditSnapshot()
			prefix := i18n.T(lang, "已更新收藏频道「")
			a.setNotice(prefix+updated.Channel.Name()+playerClosingQuote(prefix), false)
		})
}

// addChannelModalWriteInFlight is the same guard for the Add Channel form, where the form
// generation is the modal's own.
func (a *app) addChannelModalWriteInFlight() bool {
	return a.modalWriteInFlight(modalWriteAddChannel, a.channelModalGen)
}

// runsModalWritesAsync reports whether a modal save should hand its persistence to a worker.
// It needs three things: a store to write, a dispatch path to bring the result back, and a
// live UI that is actually presenting frames. Headless tests that only queue callbacks (and
// never drain them) keep the deterministic synchronous path, exactly as before BUG-025.
func (a *app) runsModalWritesAsync() bool {
	return a.store != nil && a.hasDispatcher() && a.isLiveUI()
}

func (a *app) openEditChannelModal(cfgID string, ch model.Channel, isFav bool) {
	defer a.publishUI(changeModal)
	defer a.bumpChannelFormRev()
	a.bumpEditChannelModalGen()
	a.clearModalWrites(modalWriteEditChannel)
	a.editChModalOpen, a.editChIsFav, a.editChCfgID = true, isFav, cfgID
	a.editChConfigRev, a.editChEntryID, a.editChOrigKey = a.configRevs[cfgID], ch.EntryID(), ch.Key()
	if isFav {
		a.editChOrigKey = itemSelectionID(ch, true)
		a.snapshotFavoriteForEdit(a.editChOrigKey)
	} else {
		a.clearFavoriteEditSnapshot()
	}
	a.editChOrigName, a.editChOrigURL, a.editChOrigGroup = ch.Name(), ch.URL(), ch.Group()
	a.editChOrigTvgID, a.editChOrigLogo = ch.TvgID(), ch.TvgLogo()
	a.editChOrigStreamID = strings.TrimSpace(ch[model.KeyStreamID])
	a.editChOrigStalkerCmd = strings.TrimSpace(ch[model.KeyStalkerCmd])
	a.editChOrigSnap = ch.Clone()
	a.editChName, a.editChURL, a.editChGroup = ch.Name(), ch.URL(), ch.Group()
	a.editChTvgID, a.editChTvgName, a.editChTvgShift, a.editChLogo = ch[model.KeyTvgID], ch[model.KeyTvgName], ch[model.KeyTvgShift], ch[model.KeyTvgLogo]
	a.editChUA, a.editChReferer, a.editChHeaders = ch[model.KeyHTTPUserAgent], ch[model.KeyHTTPReferrer], ch[model.KeyHTTPHeader]
	a.editChCatchup, a.editChCatchupSource = ch[model.KeyCatchup], ch[model.KeyCatchupSource]
	a.editChHTTPProxy, a.editChSOCKS5Proxy = ch[model.KeyHTTPProxy], ch[model.KeySOCKS5Proxy]
	a.editChIsFusion, a.editChFusionVideo = channelEditFusionActive(ch), ch[model.KeyFusionVideo]
	if a.editChIsFusion && strings.TrimSpace(a.editChFusionVideo) == "" {
		a.editChFusionVideo = ch.URL()
	}
	a.editChFusionAudio, a.editChVideoDelay, a.editChAudioDelay = ch[model.KeyFusionAudio], ch[model.KeyVideoDelay], ch[model.KeyAudioDelay]
	a.editChError = ""
}

// modalFormSignals holds per-window reactive signals projected from *app modal state.
type modalFormSignals struct {
	cfgMode, cfgTab *ui.Signal[int]
	cfgType         *ui.Signal[model.ConfigType]

	title, url, pasteText, username, password, mac, epgURL *ui.Signal[string]
	ua, referer, headers, proxyChoice                      *ui.Signal[string]
	refreshMins                                            *ui.Signal[float64]
	autoRefresh, noPreview, autoRefreshPreview             *ui.Signal[bool]
	autoPreviewView, hideDelay, hideBuiltinLogo, hideGroup *ui.Signal[bool]
	fetchWithHeaders, advancedOpen                         *ui.Signal[bool]

	mergeSelected    *ui.Signal[[]string]
	mergeSelectedIdx *ui.Memo[map[string]int]
	mergeQuery       *ui.Signal[string]
	mergeItems       *ui.Signal[[]mergeSourceItem]
	mergeView        *ui.Memo[[]mergeSourceItem]

	cfgError                               *ui.Signal[string]
	cfgBusy, cfgRefreshBusy, cfgCanRefresh *ui.Signal[bool]

	chMode, chTab                                           *ui.Signal[int]
	chURL, chName, chGroup, chTvgID, chTvgName, chTvgShift  *ui.Signal[string]
	chLogo, chUA, chReferer, chHeaders                      *ui.Signal[string]
	chCatchup, chCatchupSource, chHTTPProxy, chSOCKS5Proxy  *ui.Signal[string]
	chBatchText, chFusVideo, chFusAudio, chVDelay, chADelay *ui.Signal[string]
	fusVDelay, fusADelay                                    *ui.Signal[float64]
	chFusion, chEditIsFav, chBusy                           *ui.Signal[bool]
	chError                                                 *ui.Signal[string]
	favorites                                               *ui.Signal[[]model.Favorite]
	favAdded                                                *ui.Set[string]
	chGen                                                   uint64

	probeChecking                                                        *ui.Signal[bool]
	probeKind                                                            *ui.Signal[source.SniffOutcomeKind]
	probeDetail, probeURL, guideTitle, deleteTitle, dupTitle             *ui.Signal[string]
	detKind                                                              *ui.Signal[source.URLKind]
	configWindowPresent, deleteOpen, dupOpen, lanConfirmBusy, lanPending *ui.Signal[bool]
	lanURL, lanStatus, lanError, lanPendingTitle                         *ui.Signal[string]
	lanPendingCount, lanPendingQueueLen                                  *ui.Signal[int]
}

type mergeSourceItem struct {
	id, label string
	count     int
}

func newModalFormSignals() *modalFormSignals {
	s0 := func() *ui.Signal[string] { return ui.NewSignal("") }
	b0 := func() *ui.Signal[bool] { return ui.NewSignal(false) }
	i0 := func() *ui.Signal[int] { return ui.NewSignal(0) }
	f := &modalFormSignals{
		cfgMode: i0(), cfgTab: i0(), cfgType: ui.NewSignal(model.ConfigTypeRemote),
		title: s0(), url: s0(), pasteText: s0(), username: s0(), password: s0(), mac: s0(), epgURL: s0(),
		ua: s0(), referer: s0(), headers: s0(), proxyChoice: s0(),
		refreshMins: ui.NewSignal(float64(model.DefaultRefreshIntervalMinutes)),
		autoRefresh: ui.NewSignal(true), noPreview: b0(), autoRefreshPreview: b0(), autoPreviewView: b0(),
		hideDelay: b0(), hideBuiltinLogo: b0(), hideGroup: b0(), fetchWithHeaders: b0(), advancedOpen: b0(),
		mergeSelected: ui.NewSignalFunc([]string(nil), slices.Equal), mergeQuery: s0(),
		mergeItems: ui.NewSignalFunc([]mergeSourceItem(nil), slices.Equal),
		cfgError:   s0(), cfgBusy: b0(), cfgRefreshBusy: b0(), cfgCanRefresh: b0(),
		chMode: i0(), chTab: i0(),
		chURL: s0(), chName: s0(), chGroup: s0(), chTvgID: s0(), chTvgName: s0(), chTvgShift: s0(),
		chLogo: s0(), chUA: s0(), chReferer: s0(), chHeaders: s0(),
		chCatchup: s0(), chCatchupSource: s0(), chHTTPProxy: s0(), chSOCKS5Proxy: s0(),
		chBatchText: s0(), chFusVideo: s0(), chFusAudio: s0(), chVDelay: s0(), chADelay: s0(),
		fusVDelay: ui.NewSignal(float64(0)), fusADelay: ui.NewSignal(float64(0)),
		chFusion: b0(), chEditIsFav: b0(), chError: s0(), chBusy: b0(),
		favorites: ui.NewSignalFunc([]model.Favorite(nil), favoritesLookEqual), favAdded: ui.NewSet[string](),
		probeChecking: b0(), probeKind: ui.NewSignal(source.SniffOutcomeKind("")),
		probeDetail: s0(), probeURL: s0(), detKind: ui.NewSignal(source.URLKindRemote),
		configWindowPresent: b0(), guideTitle: s0(), deleteOpen: b0(), deleteTitle: s0(), dupOpen: b0(), dupTitle: s0(),
		lanURL: s0(), lanStatus: s0(), lanError: s0(), lanConfirmBusy: b0(), lanPending: b0(),
		lanPendingTitle: s0(), lanPendingCount: i0(), lanPendingQueueLen: i0(),
	}
	f.mergeSelectedIdx = ui.NewMemoFunc(func() map[string]int {
		sel := f.mergeSelected.Get()
		if len(sel) == 0 {
			return nil
		}
		m := make(map[string]int, len(sel))
		for i, id := range sel {
			m[id] = i
		}
		return m
	}, maps.Equal)
	f.mergeView = ui.NewMemoFunc(func() []mergeSourceItem {
		items, idxMap := f.mergeItems.Get(), f.mergeSelectedIdx.Get()
		unselectedRank := len(idxMap)
		query := strings.ToLower(strings.TrimSpace(f.mergeQuery.Get()))
		rank := func(id string) int {
			if i, ok := idxMap[id]; ok {
				return i
			}
			return unselectedRank
		}
		out := make([]mergeSourceItem, 0, len(items))
		for _, it := range items {
			if query == "" || strings.Contains(strings.ToLower(it.label), query) {
				out = append(out, it)
			}
		}
		slices.SortStableFunc(out, func(x, y mergeSourceItem) int { return rank(x.id) - rank(y.id) })
		return out
	}, slices.Equal)
	return f
}

func favoritesLookEqual(a, b []model.Favorite) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Key != b[i].Key || a[i].Channel.Name() != b[i].Channel.Name() ||
			a[i].Channel.URL() != b[i].Channel.URL() || a[i].Channel.Group() != b[i].Channel.Group() {
			return false
		}
	}
	return true
}

func ensureSignal[T comparable](p **ui.Signal[T], zero T) {
	if *p == nil {
		*p = ui.NewSignal(zero)
	}
}

func (a *app) ensureModalSignals(w *windowSignals) {
	if w == nil {
		return
	}
	m := &w.modal
	for _, b := range []**ui.Signal[bool]{
		&m.addConfigOpen, &m.editConfigOpen, &m.guideOpen, &m.shareOpen,
		&m.deepLinkConfirmOpen, &m.addChannelOpen, &m.editChannelOpen, &m.lanOpen,
	} {
		ensureSignal(b, false)
	}
	for _, r := range []**ui.Signal[uint64]{&m.configFormRev, &m.channelFormRev, &m.shareRev, &m.lanRev} {
		ensureSignal(r, 0)
	}
	if w.settings.userProxies == nil {
		w.settings.userProxies = ui.NewSignalFunc(slices.Clone(a.userProxies), slices.Equal)
	}
}

// modalRevSet names the form revision signals of one mounted window. Model
// resets bump them so an open sheet's local signals are re-seeded.
type modalRevSet struct {
	config, channel, share *ui.Signal[uint64]
}

var (
	a9ModalRevsMu sync.Mutex
	a9ModalRevs   = map[*app]map[*modalRevSet]struct{}{}
)

func (a *app) registerModalRevs(revs *modalRevSet) {
	if a == nil || revs == nil {
		return
	}
	a9ModalRevsMu.Lock()
	set := a9ModalRevs[a]
	if set == nil {
		set = map[*modalRevSet]struct{}{}
		a9ModalRevs[a] = set
	}
	set[revs] = struct{}{}
	a9ModalRevsMu.Unlock()
}

func (a *app) unregisterModalRevs(revs *modalRevSet) {
	if a == nil || revs == nil {
		return
	}
	a9ModalRevsMu.Lock()
	if set := a9ModalRevs[a]; set != nil {
		delete(set, revs)
		if len(set) == 0 {
			delete(a9ModalRevs, a)
		}
	}
	a9ModalRevsMu.Unlock()
}

func (a *app) bumpModalRevs(config, channel, share bool) {
	if a == nil {
		return
	}
	a9ModalRevsMu.Lock()
	var hosts []*modalRevSet
	for revs := range a9ModalRevs[a] {
		hosts = append(hosts, revs)
	}
	a9ModalRevsMu.Unlock()
	bump := func(sig *ui.Signal[uint64]) {
		if sig != nil {
			sig.Update(func(v uint64) uint64 { return v + 1 })
		}
	}
	for _, revs := range hosts {
		if config {
			bump(revs.config)
		}
		if channel {
			bump(revs.channel)
		}
		if share {
			bump(revs.share)
		}
	}
}

func (a *app) bumpConfigFormRev()  { a.bumpModalRevs(true, false, false) }
func (a *app) bumpChannelFormRev() { a.bumpModalRevs(false, true, false) }
func (a *app) bumpShareFormRev()   { a.bumpModalRevs(false, false, true) }

// uiCompletion adapts a model commit's completion runner to the typed UI
// publication path: the changes publish once the completion has run.
func (a *app) uiCompletion(changes uiChange) func(func()) {
	return func(fn func()) { a.dispatchUI(changes, fn) }
}

// projectModalSignals copies the canonical modal model into one window's local
// signals. It runs in a Watch apply, never in a view body.
func (a *app) projectModalSignals(w *windowSignals, f *modalFormSignals) {
	if w == nil || f == nil {
		return
	}
	m := &w.modal
	m.addConfigOpen.Set(a.addModalOpen)
	m.editConfigOpen.Set(a.editCfgModalOpen)
	m.guideOpen.Set(a.guideModalOpen)
	m.shareOpen.Set(a.shareLinkOpen)
	m.deepLinkConfirmOpen.Set(a.deepLinkPlayConfirmOpen)
	m.addChannelOpen.Set(a.channelModalOpen)
	m.editChannelOpen.Set(a.editChModalOpen)
	m.lanOpen.Set(a.lanModalOpen)
	if w.settings.userProxies != nil {
		if cur := w.settings.userProxies.Peek(); !slices.Equal(cur, a.userProxies) {
			w.settings.userProxies.Set(slices.Clone(a.userProxies))
		}
	}

	cfgMode := 0
	switch {
	case a.addModalOpen:
		cfgMode = 1
	case a.editCfgModalOpen:
		cfgMode = 2
	}
	f.cfgMode.Set(cfgMode)

	chMode := 0
	switch {
	case a.channelModalOpen:
		chMode = 1
	case a.editChModalOpen:
		chMode = 2
	}
	f.chMode.Set(chMode)

	f.deleteOpen.Set(a.deleteConfirmOpen)
	var dupOpen bool
	var dupTitle string
	if v, ok := duplicateConfigPrompts.Load(a); ok {
		prompt := v.(*duplicateConfigPrompt)
		prompt.mu.Lock()
		dupOpen, dupTitle = prompt.open, prompt.title
		prompt.mu.Unlock()
	}
	f.dupOpen.Set(dupOpen)

	if cfgMode == 0 && chMode == 0 && !a.guideModalOpen && !a.shareLinkOpen &&
		!a.deepLinkPlayConfirmOpen && !a.lanModalOpen && !a.deleteConfirmOpen && !dupOpen {
		return
	}

	f.configWindowPresent.Set(a.hasConfigFormWindow())
	if a.guideModalOpen {
		f.guideTitle.Set(a.guideModalTitle)
	}
	if a.deleteConfirmOpen {
		f.deleteTitle.Set(a.deleteConfirmCfgTitle)
	}
	if dupOpen {
		f.dupTitle.Set(dupTitle)
	}

	if cfgMode != 0 {
		f.cfgTab.Set(a.addTabIndex)
		f.mergeQuery.Set(a.mergeSearchQuery)
		if cfgMode == 2 {
			a.editCfgProxyID = a.resolveNamedProxyChoice(a.editCfgProxyID)
			a.editCfgMergeSelectedIDs = a.pruneMergeSelection(a.editCfgMergeSelectedIDs, a.editCfgID)
			projectConfigDraftFields(f, a.editCfgType, a.editCfgTitle, a.editCfgURL, "", a.editCfgUsername, a.editCfgPassword, a.editCfgPassword,
				a.editCfgEPGURL, a.editCfgUA, a.editCfgReferer, a.editCfgHeaders, a.editCfgProxyID, a.editCfgRefreshMins,
				a.editCfgAutoRefresh, a.editCfgNoPreview, a.editCfgAutoRefreshPreview, a.editCfgHideDelay, a.editCfgHideBuiltinLogo,
				a.editCfgHideGroup, a.editCfgFetchWithHeaders, a.editCfgAdvancedOpen, a.editCfgMergeSelectedIDs,
				a.editCfgError, a.editConfigSaveOwnedBy(a.addModalGen), a.busyMessage != "", a.editConfigCanRefresh())
		} else {
			a.formProxyChoice = a.resolveNamedProxyChoice(a.formProxyChoice)
			a.mergeSelectedIDs = a.pruneMergeSelection(a.mergeSelectedIDs, "")
			projectConfigDraftFields(f, model.ConfigTypeRemote, a.formTitle, a.formURL, a.formPasteText, a.formUsername, a.formPassword, a.formMAC,
				a.formEPGURL, a.formUA, a.formReferer, a.formHeaders, a.formProxyChoice, a.formRefreshMins,
				a.formAutoRefresh, a.formNoPreview, a.formAutoRefreshPreview, a.formHideDelay, a.formHideBuiltinLogo,
				a.formHideGroup, a.formFetchWithHeaders, a.formAdvancedOpen, a.mergeSelectedIDs,
				a.formError, a.addModalBusy, false, false)
		}
		var merge *model.Config
		if cfgMode == 2 {
			merge = a.findConfigByID(a.editCfgID)
		}
		items := make([]mergeSourceItem, 0, len(a.configs))
		for _, cfg := range a.configs {
			if mergeSourceAvailableForEdit(cfg, merge) {
				items = append(items, mergeSourceItem{id: cfg.ID, label: cfg.DisplayTitle(), count: cfg.ChannelCount})
			}
		}
		f.mergeItems.Set(items)

		probe := a.addLinkProbeView()
		f.probeChecking.Set(probe.checking)
		f.probeKind.Set(probe.kind)
		f.probeDetail.Set(probe.detail)
		f.probeURL.Set(probe.url)
		f.detKind.Set(source.DetectURL(a.formURL).Kind)
	}

	if chMode != 0 {
		f.chTab.Set(a.channelModalTab)
		if chMode == 2 {
			projectChannelDraftFields(f, a.editChName, a.editChURL, a.editChGroup, a.editChTvgID, a.editChTvgName, a.editChTvgShift,
				a.editChLogo, a.editChUA, a.editChReferer, a.editChHeaders, a.editChCatchup, a.editChCatchupSource,
				a.editChHTTPProxy, a.editChSOCKS5Proxy, "", a.editChFusionVideo, a.editChFusionAudio, 0, 0,
				a.editChVideoDelay, a.editChAudioDelay, a.editChIsFusion, a.editChIsFav, a.editChError, a.editChannelModalWriteInFlight())
		} else {
			projectChannelDraftFields(f, a.chFormName, a.chFormURL, a.chFormGroup, a.chFormTvgID, a.chFormTvgName, "",
				a.chFormLogo, a.chFormUA, a.chFormReferer, a.chFormHeaders, a.chFormCatchup, a.chFormCatchupSource,
				a.chFormHTTPProxy, a.chFormSOCKS5Proxy, a.chFormBatchText, a.chFusionVideoURL, a.chFusionAudioURL,
				a.chFusionVideoDelay, a.chFusionAudioDelay, "", "", false, false, a.channelFormError,
				a.channelModalBusy || a.addChannelModalWriteInFlight())
		}
		if f.chGen != a.channelModalGen {
			f.chGen = a.channelModalGen
			f.favAdded.Clear()
		}
		f.favorites.Set(slices.Clone(a.favorites))
	}

	if a.lanModalOpen {
		f.lanURL.Set(a.lanURL)
		f.lanStatus.Set(a.lanStatus)
		f.lanError.Set(a.lanError)
		f.lanConfirmBusy.Set(a.lanConfirmBusy)
		pending := a.lanPendingPrepared != nil && a.lanPendingSession == a.lanSessionID
		f.lanPending.Set(pending)
		f.lanPendingTitle.Set(a.lanPendingTitle)
		f.lanPendingCount.Set(a.lanPendingCount)
		f.lanPendingQueueLen.Set(len(a.lanPendingQueue))
	}
}

type modalSeedState struct {
	visible bool
	rev     uint64
}

// watchModalSeed re-seeds a form on a revision bump, but only while the window
// is visible: hidden windows drop the revision dependency and catch up on show.
func (a *app) watchModalSeed(w *windowSignals, rev *ui.Signal[uint64], seed func()) {
	if w == nil || rev == nil || seed == nil {
		return
	}
	ui.Watch(func() modalSeedState {
		if w.hidden != nil && w.hidden.Get() {
			return modalSeedState{}
		}
		return modalSeedState{visible: true, rev: rev.Get()}
	}, func(cur, _ modalSeedState) {
		if cur.visible && w.alive {
			seed()
		}
	})
}

func (a *app) watchModalSignals(w *windowSignals, f *modalFormSignals) {
	a.watchWindowUI(w, changeModal|changeCatalog|changeSettings|changeAppearance|changeNavigation, func() {
		a.projectModalSignals(w, f)
	})
	a.watchModalSeed(w, w.modal.configFormRev, func() { a.projectModalSignals(w, f) })
	a.watchModalSeed(w, w.modal.channelFormRev, func() { a.projectModalSignals(w, f) })
}

func projectConfigDraftFields(
	f *modalFormSignals, cfgType model.ConfigType, title, url, paste, user, pass, mac, epgURL, ua, ref, hdrs, proxy string,
	refreshMins float64, autoRef, noPrev, autoPrev, hideDelay, hideLogo, hideGrp, fetchHdrs, advOpen bool,
	mergeSel []string, errMsg string, busy, refBusy, canRef bool,
) {
	f.cfgType.Set(cfgType)
	f.title.Set(title)
	f.url.Set(url)
	if paste != "" || f.cfgMode.Peek() != 2 {
		f.pasteText.Set(paste)
	}
	f.username.Set(user)
	f.password.Set(pass)
	f.mac.Set(mac)
	f.epgURL.Set(epgURL)
	f.ua.Set(ua)
	f.referer.Set(ref)
	f.headers.Set(hdrs)
	f.proxyChoice.Set(proxy)
	f.refreshMins.Set(refreshMins)
	f.autoRefresh.Set(autoRef)
	f.noPreview.Set(noPrev)
	f.autoRefreshPreview.Set(autoPrev)
	f.autoPreviewView.Set(autoPrev && !noPrev)
	f.hideDelay.Set(hideDelay)
	f.hideBuiltinLogo.Set(hideLogo)
	f.hideGroup.Set(hideGrp)
	f.fetchWithHeaders.Set(fetchHdrs)
	f.advancedOpen.Set(advOpen)
	f.mergeSelected.Set(slices.Clone(mergeSel))
	f.cfgError.Set(errMsg)
	f.cfgBusy.Set(busy)
	f.cfgRefreshBusy.Set(refBusy)
	f.cfgCanRefresh.Set(canRef)
}

func projectChannelDraftFields(
	f *modalFormSignals, name, url, grp, tvgID, tvgName, tvgShift, logo, ua, ref, hdrs, catchup, catchupSrc, httpP, socks5P, batch, fusV, fusA string,
	fusVD, fusAD float64, vDelay, aDelay string, fusion, isFav bool, errMsg string, busy bool,
) {
	f.chName.Set(name)
	f.chURL.Set(url)
	f.chGroup.Set(grp)
	f.chTvgID.Set(tvgID)
	f.chTvgName.Set(tvgName)
	f.chTvgShift.Set(tvgShift)
	f.chLogo.Set(logo)
	f.chUA.Set(ua)
	f.chReferer.Set(ref)
	f.chHeaders.Set(hdrs)
	f.chCatchup.Set(catchup)
	f.chCatchupSource.Set(catchupSrc)
	f.chHTTPProxy.Set(httpP)
	f.chSOCKS5Proxy.Set(socks5P)
	if f.chMode.Peek() != 2 {
		f.chBatchText.Set(batch)
		f.fusVDelay.Set(fusVD)
		f.fusADelay.Set(fusAD)
	}
	f.chFusVideo.Set(fusV)
	f.chFusAudio.Set(fusA)
	f.chVDelay.Set(vDelay)
	f.chADelay.Set(aDelay)
	f.chFusion.Set(fusion)
	f.chEditIsFav.Set(isFav)
	f.chError.Set(errMsg)
	f.chBusy.Set(busy)
}

func (a *app) initModalFormHost(w *windowSignals) *modalFormSignals {
	a.ensureModalSignals(w)
	f := newModalFormSignals()
	revs := &modalRevSet{config: w.modal.configFormRev, channel: w.modal.channelFormRev, share: w.modal.shareRev}
	a.registerModalRevs(revs)
	ui.OnCleanup(func() { a.unregisterModalRevs(revs) })
	a.watchModalSignals(w, f)
	return f
}

func (a *app) mountModals(w *windowSignals) {
	if w == nil {
		return
	}
	f := a.initModalFormHost(w)
	a.mountGuideModal(w, f)
	a.mountAddConfigFallback(w, f)
	a.mountEditConfigFallback(w, f)
	a.mountDuplicateConfigAlert(w, f)
	a.mountAddChannelModal(w, f)
	a.mountLANUploadModal(w, f)
	a.mountDeleteConfirmModal(w, f)
	a.mountEditChannelModal(w, f)
	a.mountChannelModals(w)
	a.mountScanModal(w)
	a.mountShareLinkModal(w)
}

func (a *app) standaloneModalWindow(mount func(*windowSignals, *modalFormSignals)) {
	a.mountWindowUI(windowMain, func(w *windowSignals) {
		applyAPTVTheme(w, false)
		ui.Current().Root().Style(theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgLayout) }))
		mount(w, a.initModalFormHost(w))
	})()
}

func (a *app) mountGuideModal(w *windowSignals, f *modalFormSignals) {
	tr := trFunc(w)
	lobeModalKeyed("modal-guide", w.modal.guideOpen, func() {
		a.guideModalOpen = false
		a.publishUI(changeModal)
	}, func() {
		ui.DynamicOn(func() string { return string(w.appearance.resolvedLang.Get()) }, func(string) {
			title := func() string {
				if f.guideTitle.Get() != "" {
					return f.guideTitle.Get()
				}
				return i18n.TForLang(w.appearance.resolvedLang.Get(), "如何开始?")
			}
			ui.Column().Style(a9ModalWidth(w, 440), s.Gap(14)).Children(func() {
				lobeModalHeader(title, staticBool(false), "guide-close", tr("关闭"), func() {
					a.guideModalOpen = false
					a.publishUI(changeModal)
				})
				ui.Text(tr("点击「配置」页右上角添加按钮，导入 M3U/TXT 订阅、本地文件、Xtream Codes 或 Stalker Portal 直播源，即可播放直播、查看 EPG 节目单、回看、投屏及开启 AI 实时字幕。")).
					Style(a9SecondaryTextStyle(), s.FontSize(13))
				ui.Row().Style(s.Gap(8), s.Justify(s.End)).Children(func() {
					ui.Show(func() bool { return a.settings.showConfigTab }, func() {
						action.Button(tr("前往配置中心"), action.ButtonProps{Variant: action.Default}).OnClick(func() {
							a.guideModalOpen = false
							a.activeTab = "configs"
							a.publishUI(changeModal | changeNavigation)
						})
					})
					action.Button(tr("添加订阅配置"), action.ButtonProps{Variant: action.Primary}).OnClick(func() {
						a.guideModalOpen = false
						a.openAddConfigModal(0)
					})
				})
			})
		})
	})
}

// renderConfigDisplaySwitches renders the 更新与显示 card of a config form.
func (a *app) renderConfigDisplaySwitches(w *windowSignals, f *modalFormSignals, keyPrefix string, showAutoRefresh, showPreviewSwitches, showHideDelay bool, disabled func() bool) {
	tr := trFunc(w)

	type switchItem struct {
		key      string
		label    func() string
		val      *ui.Signal[bool]
		disabled func() bool
		muted    func() bool
	}
	var items []switchItem
	if showAutoRefresh {
		items = append(items, switchItem{key: keyPrefix + "-auto-ref", label: tr("自动刷新配置"), val: f.autoRefresh, disabled: disabled, muted: staticBool(false)})
	}
	if showPreviewSwitches {
		items = append(items,
			switchItem{key: keyPrefix + "-no-prev", label: tr("关闭预览图"), val: f.noPreview, disabled: disabled, muted: staticBool(false)},
			switchItem{key: keyPrefix + "-auto-prev", label: tr("自动刷新预览图"), val: f.autoPreviewView,
				disabled: func() bool { return disabled() || f.noPreview.Get() }, muted: func() bool { return f.noPreview.Get() }},
		)
	}
	if showHideDelay {
		items = append(items, switchItem{key: keyPrefix + "-hide-delay", label: tr("关闭延迟检测"), val: f.hideDelay, disabled: disabled, muted: staticBool(false)})
	}
	items = append(items,
		switchItem{key: keyPrefix + "-hide-logo", label: tr("关闭内置台标"), val: f.hideBuiltinLogo, disabled: disabled, muted: staticBool(false)},
		switchItem{key: keyPrefix + "-hide-grp", label: tr("不显示分组"), val: f.hideGroup, disabled: disabled, muted: staticBool(false)},
	)

	commit := func(it switchItem) func() {
		return func() {
			switch it.key {
			case keyPrefix + "-auto-ref":
				a.cfgSetBool(f, f.autoRefresh, &a.formAutoRefresh, &a.editCfgAutoRefresh)
			case keyPrefix + "-no-prev":
				a.cfgSetBool(f, f.noPreview, &a.formNoPreview, &a.editCfgNoPreview)
				f.autoPreviewView.Set(f.autoRefreshPreview.Peek() && !f.noPreview.Peek())
			case keyPrefix + "-auto-prev":
				on := f.autoPreviewView.Peek()
				f.autoRefreshPreview.Set(on)
				a.cfgSetBool(f, f.autoRefreshPreview, &a.formAutoRefreshPreview, &a.editCfgAutoRefreshPreview)
			case keyPrefix + "-hide-delay":
				a.cfgSetBool(f, f.hideDelay, &a.formHideDelay, &a.editCfgHideDelay)
			case keyPrefix + "-hide-logo":
				a.cfgSetBool(f, f.hideBuiltinLogo, &a.formHideBuiltinLogo, &a.editCfgHideBuiltinLogo)
			case keyPrefix + "-hide-grp":
				a.cfgSetBool(f, f.hideGroup, &a.formHideGroup, &a.editCfgHideGroup)
			}
		}
	}

	renderCell := func(it switchItem) {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Padding(9, 16), s.Gap(10)).Children(func() {
			label := ui.Text(it.label).Style(
				s.FontSize(12.5),
				s.Grow(1),
				s.MinWidth(s.Px(0)),
				s.SingleLine(true),
				// theme.Style captures this window's tokens instead of
				// the shared token helper, whose ui.Current() panics when an async
				// conflict/error callback evaluates the style outside a window.
				theme.Style(func(tk *theme.Tokens) s.Attr {
					if it.muted() {
						return s.TextColor(tk.TextDescription)
					}
					return s.TextColor(tk.Text)
				}),
			)
			label.Style(s.Dynamic(func() s.Attr {
				if it.disabled != nil && it.disabled() {
					return s.Attr{}
				}
				return s.Cursor(s.CursorPointer)
			}))
			choice.Switch(it.val, choice.SwitchProps{Size: theme.Middle, LabelText: it.label}).
				Style(s.NoShrink(true)).
				Disabled(it.disabled).
				OnChange(commit(it))
		})
	}

	ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
		ui.Text(tr("更新与显示")).Style(s.FontSize(12), s.FontWeight(600), a9SecondaryTextStyle(), s.Padding(0, 4))
		layout.Block(layout.BlockProps{Variant: layout.BlockOutlined}).
			Style(s.Width(s.Fill), a9RadiusLGStyle(), s.Padding(2, 0), s.Gap(0)).
			Children(func() {
				ui.DynamicOn(func() bool {
					winW := w.size.Get().Width
					return winW <= 0 || winW >= 500
				}, func(twoCol bool) {
					rowCount := 0
					emitDivider := func() {
						if rowCount > 0 {
							ui.Box().Style(s.Width(s.Fill), s.Padding(0, 16)).Children(a9DividerLine)
						}
						rowCount++
					}
					if twoCol {
						for i := 0; i < len(items); i += 2 {
							emitDivider()
							left := items[i]
							if i+1 == len(items) {
								renderCell(left)
								break
							}
							right := items[i+1]
							ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(0)).Children(func() {
								ui.Column().Style(s.Grow(1), s.MinWidth(s.Px(0))).Children(func() { renderCell(left) })
								ui.Box().Style(s.Width(1), s.Height(20), a9BorderLineStyle(), s.NoShrink(true))
								ui.Column().Style(s.Grow(1), s.MinWidth(s.Px(0))).Children(func() { renderCell(right) })
							})
						}
					} else {
						for _, it := range items {
							emitDivider()
							renderCell(it)
						}
					}
					ui.Show(func() bool { return showAutoRefresh && f.autoRefresh.Get() }, func() {
						emitDivider()
						ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Padding(8, 16), s.Gap(12)).Children(func() {
							ui.Text(tr("刷新间隔（分钟）")).Style(s.FontSize(12.5), a9SecondaryTextStyle(), s.Grow(1), s.MinWidth(s.Px(0)), s.SingleLine(true))
							lobeNumberInputSized(f.refreshMins, 30, 1440, 30, 96, disabled, func(float64) {
								a.cfgSetFloat(f, f.refreshMins, &a.formRefreshMins, &a.editCfgRefreshMins)
							})
						})
					})
				})
			})
	})
}

// renderConfigAdvancedSection renders the collapsible 高级设置 card of a config
// form: headers, EPG, fetch consent and the per-config proxy picker.
func (a *app) renderConfigAdvancedSection(w *windowSignals, f *modalFormSignals, keyPrefix string, open *ui.Signal[bool], showFetchConsent, showProxy bool, disabled func() bool, edit bool) {
	tr := trFunc(w)
	langNow := func() string { return string(w.appearance.resolvedLang.Peek()) }
	t := func(key string) string { return i18n.T(langNow(), key) }

	configured := func() int {
		n := 0
		if strings.TrimSpace(f.ua.Get()) != "" {
			n++
		}
		if strings.TrimSpace(f.referer.Get()) != "" {
			n++
		}
		if strings.TrimSpace(f.headers.Get()) != "" {
			n++
		}
		if strings.TrimSpace(f.epgURL.Get()) != "" {
			n++
		}
		if showFetchConsent && f.fetchWithHeaders.Get() {
			n++
		}
		if showProxy && strings.TrimSpace(f.proxyChoice.Get()) != "" {
			n++
		}
		return n
	}
	subtitle := func() string {
		if n := configured(); n > 0 {
			return fmt.Sprintf(i18n.TForLang(w.appearance.resolvedLang.Get(), "已配置 %d 项"), n)
		}
		return i18n.TForLang(w.appearance.resolvedLang.Get(), "User-Agent、Referer、Header、EPG、代理")
	}

	layout.Block(layout.BlockProps{Variant: layout.BlockOutlined}).
		Style(s.Width(s.Fill), a9RadiusLGStyle(), s.Padding(0), s.Gap(0), s.Overflow(s.Clip)).
		Children(func() {
			toggle := ui.ButtonBase().
				Style(
					s.Direction(s.Horizontal), s.Width(s.Fill), s.Align(s.Center), s.Justify(s.SpaceBetween),
					s.Padding(12, 16), s.Gap(12), s.Cursor(s.CursorPointer),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.Hover(s.Background(tk.FillQuaternary)) }),
				).
				Label(tr("高级设置"))
			toggle.OnClick(func() {
				next := !open.Peek()
				open.Set(next)
				if edit {
					a.editCfgAdvancedOpen = next
				} else {
					a.formAdvancedOpen = next
					a.settings.addConfigAdvancedExpanded = next
					if err := a.persistUIState(); err != nil {
						a.setNotice(t("保存设置失败：")+err.Error(), true)
					}
				}
				a.publishUI(changeModal | changeSettings | changeNotices)
			})
			toggle.Children(func() {
				ui.Column().Style(s.Grow(1), s.MinWidth(s.Px(0)), s.Align(s.Start), s.Gap(2)).Children(func() {
					ui.Text(tr("高级设置")).Style(s.FontSize(13), s.FontWeight(600), a9HeadingTextStyle(), s.SingleLine(true))
					ui.Text(subtitle).Style(s.FontSize(11.5), a9DescriptionTextStyle(), s.SingleLine(true))
				})
				chev := lobeDisclosureChevron()
				ui.Icon(func() *ui.SVG {
					if open.Get() {
						return lucide.ChevronDown()
					}
					return chev()
				}).Style(s.FontSize(14), a9SecondaryTextStyle(), s.NoShrink(true))
			})

			ui.Show(open.Get, func() {
				a9DividerLine()
				ui.Column().Style(s.Width(s.Fill), s.Padding(14, 16, 16, 16), s.Gap(12)).Children(func() {
					configFormFieldRow(w, func() {
						ui.Field("User-Agent", func() {
							lobeInput(f.ua, tr("可选"), disabled, staticBool(false)).
								Label("User-Agent").
								OnChange(func() {
									a.cfgSetString(f, f.ua, &a.formUA, &a.editCfgUA)
									if !edit {
										a.invalidateAddLinkProbe()
										a.publishUI(changeModal)
									}
								})
						})
					}, func() {
						ui.Field("Referer", func() {
							lobeInput(f.referer, tr("可选"), disabled, staticBool(false)).
								OnChange(func() {
									a.cfgSetString(f, f.referer, &a.formReferer, &a.editCfgReferer)
									if !edit {
										a.invalidateAddLinkProbe()
										a.publishUI(changeModal)
									}
								})
						})
					})

					invalidHeaders := cfgErrMatches(w, f.cfgError, "自定义请求头 (每行 Key: Value)")
					ui.Field(t("自定义 Header"), func() {
						lobeTextArea(f.headers, tr("每行一条 Name: Value 或 Name=Value"), 2, 4, disabled, invalidHeaders).
							OnChange(func() {
								a.cfgSetString(f, f.headers, &a.formHeaders, &a.editCfgHeaders)
								if !edit {
									a.invalidateAddLinkProbe()
									a.publishUI(changeModal)
								}
							})
					}).Error(errTextWhen(f.cfgError, invalidHeaders))

					invalidEPG := cfgErrMatches(w, f.cfgError, "专属 EPG 地址必须为有效的 http:// 或 https:// 地址")
					ui.Field(t("专属 EPG 地址"), func() {
						lobeInput(f.epgURL, tr("可选，优先于全局 EPG"), disabled, invalidEPG).
							OnChange(func() { a.cfgSetString(f, f.epgURL, &a.formEPGURL, &a.editCfgEPGURL) })
					}).Error(errTextWhen(f.cfgError, invalidEPG))

					if showFetchConsent {
						choice.Checkbox(f.fetchWithHeaders, tr("将以上请求头用于添加配置"), choice.CheckboxProps{}).
							Disabled(disabled).
							OnChange(func() { a.cfgSetBool(f, f.fetchWithHeaders, &a.formFetchWithHeaders, &a.editCfgFetchWithHeaders) })
					}
					if showProxy {
						ui.Field(t("配置专属代理"), func() {
							ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
								ui.Column().Style(s.Grow(1), s.MinWidth(s.Px(0))).Children(func() {
									lobeSelectOptions(f.proxyChoice,
										func() []field.SelectOption {
											// Reactive sources: a rename/delete in Settings or a
											// live language switch updates the open picker.
											return buildProxySelectOptions(w.settings.userProxies.Get(), w.appearance.resolvedLang.Get())
										},
										0, disabled,
										func(string) {
											a.cfgSetString(f, f.proxyChoice, &a.formProxyChoice, &a.editCfgProxyID)
											a.invalidateAddLinkProbe()
											a.publishUI(changeModal)
										})
								})
								lobeButton(tr("+ 添加代理"), action.ButtonProps{Variant: action.Default, Size: theme.Middle}, disabled).
									OnClick(func() {
										a.openNewProxySheet()
										a.openSettingsWindow()
										// An already-open Settings window switches to the sheet on
										// this publish; opening it fresh reads the state at mount.
										a.publishUI(changeSettings)
									})
							})
						})
					}
				})
			})
		})
}

// editConfigTypeTag localizes the type badge above the Edit Config form. Callers
// pass the form's own type and the window's resolved language as signals, so the
// badge follows a switch to another config and a live OS locale change.
func editConfigTypeTag(cfgType model.ConfigType, lang i18n.Lang) string {
	name := cfgType.DisplayName()
	translated := i18n.TForLang(lang, name)
	if lang == i18n.LangZhHans || translated != name {
		return translated
	}
	switch cfgType {
	case model.ConfigTypeRemote:
		return i18n.TForLang(lang, "订阅配置")
	case model.ConfigTypeLocal:
		return i18n.TForLang(lang, "本地配置")
	case model.ConfigTypeBlank:
		return i18n.TForLang(lang, "空白配置")
	case model.ConfigTypeMerge:
		return i18n.TForLang(lang, "聚合配置")
	case model.ConfigTypeLike:
		return i18n.TForLang(lang, "收藏")
	default:
		return translated
	}
}

// convertAddFormToXtream rewrites the Add form's detected Xtream address into
// service URL plus credentials and switches the form to the Xtream tab. The
// config window's native title names the tab it opened with, so it is retitled
// in place too; otherwise the OS title stays "添加订阅配置" over an Xtream form.
func (a *app) convertAddFormToXtream(rawURL string) {
	det := source.DetectURL(strings.TrimSpace(rawURL))
	a.addTabIndex = 4
	a.formURL = det.ServerURL
	a.formUsername = det.Username
	a.formPassword = det.Password
	if a.formTitle == "" {
		a.formTitle = det.Title
	}
	a.formError = ""
	a.syncConfigFormNativeTitle()
	a.publishUI(changeModal)
}

// syncConfigFormNativeTitle retitles an open Add/Edit Config window after its
// tab changed under it. The manager's stored key moves with the new title, so a
// later language change re-translates the tab on screen rather than the one the
// window opened with.
func (a *app) syncConfigFormNativeTitle() {
	v, ok := windowManagers.Load(a)
	if !ok {
		return
	}
	m, ok := v.(*windowManager)
	if !ok || m == nil {
		return
	}
	key := configFormTitleKeyForApp(a, "")
	m.mu.Lock()
	win := m.configFormWin
	m.configFormTitleKey = key
	m.mu.Unlock()
	if win != nil {
		applyWindowTitle(win, i18n.T(a.settings.language, key))
	}
}

// configFormWindowView renders the independent Add / Edit Config window.
func (a *app) configFormWindowView() {
	a.mountWindowUI(windowConfigForm, a.mountConfigForm)()
}

func (a *app) mountConfigForm(w *windowSignals) {
	if w == nil {
		return
	}
	applyAPTVTheme(w, false)
	f := a.initModalFormHost(w)
	a.mountToastFor(w)
	ui.Current().Root().Style(theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgLayout) }))
	ui.DynamicOn(func() string { return string(w.appearance.resolvedLang.Get()) }, func(string) {
		a.mountConfigFormContent(w, f)
	})
	a.mountDuplicateConfigAlert(w, f)
}

func (a *app) mountConfigFormContent(w *windowSignals, f *modalFormSignals) {
	ui.Shortcut(0, ui.KeyEscape, func() {
		if ui.Current().ShortcutRepeated() {
			return
		}
		// The duplicate-config confirmation above this form owns Escape itself.
		if a.duplicateConfigPromptOpen() {
			return
		}
		switch {
		case a.addModalOpen:
			if a.addModalBusy {
				return
			}
			a.closeAddConfigModal()
		case a.editCfgModalOpen:
			a.closeEditConfigModal()
		}
	})
	ui.Shortcut(ui.Cmd, ui.KeyEnter, a.submitConfigForm)

	ui.Column().Key("cfg-form-win-root").Style(s.Width(s.Fill), s.Height(s.Fill), s.Gap(0)).Children(func() {
		title := func() string {
			switch f.cfgMode.Get() {
			case 1:
				return addConfigFormTitle(string(w.appearance.resolvedLang.Get()), f.cfgTab.Get())
			case 2:
				return i18n.TForLang(w.appearance.resolvedLang.Get(), "修改配置")
			}
			return ""
		}
		barStyle := s.Dynamic(func() s.Attr {
			bar := w.titleBar.Get()
			dir := lobeLangDirection(string(w.appearance.resolvedLang.Get()))
			padL, padR := titleBarEdgeInsets(dir, bar, true)
			padL = max(max(padL, bar.Left)+8, 16)
			padR = max(max(padR, bar.Right)+8, 16)
			return s.Of(s.Height(s.Px(max(resolvedTitleBarHeight(bar), 42))), s.Padding(0, padR, 0, padL))
		})
		bar := ui.Row().Key("cfg-form-titlebar").
			Style(s.Width(s.Fill), s.NoShrink(true), s.Align(s.Center), s.Gap(8), a9ContainerBgStyle(), barStyle)
		bar.DragWindow()
		bar.Children(func() {
			ui.Text(title).Style(s.FontSize(13.5), s.FontWeight(600), a9HeadingTextStyle(), s.SingleLine(true))
			ui.Show(func() bool { return f.cfgMode.Get() == 2 }, func() {
				lobeTag(func() string {
					return editConfigTypeTag(f.cfgType.Get(), w.appearance.resolvedLang.Get())
				}, "", display.TagFilled).Style(s.NoShrink(true))
			})
			ui.Spacer()
		})
		a9DividerLine()
		ui.Column().Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(s.Px(0))).Children(func() {
			ui.Dynamic(func() {
				switch f.cfgMode.Get() {
				case 1:
					a.renderAddConfigFormBody(w, f, true)
				case 2:
					a.renderEditConfigFormBody(w, f, true)
				}
			})
		})
	})
}

// renderConfigFormShell lays out a config form's scrollable body and grounded
// bottom footer bar for the independent window and the in-window fallback.
func (a *app) renderConfigFormShell(w *windowSignals, f *modalFormSignals, scrollKey string, inWindow bool, body, footer func()) {
	a.renderConfigFormShellWithAlert(w, f, scrollKey, inWindow, nil, body, footer)
}

// renderConfigFormShellWithAlert pins a form-level alert outside the scroll
// area above the scroll body so validation stays visible beside the footer.
func (a *app) renderConfigFormShellWithAlert(w *windowSignals, f *modalFormSignals, scrollKey string, inWindow bool, alertMsg func() string, body, footer func()) {
	alertShows := func() bool { return alertMsg != nil && alertMsg() != "" }
	if alertMsg != nil {
		ui.Show(alertShows, func() {
			slot := ui.Column().Style(s.Width(s.Fill), s.NoShrink(true))
			if inWindow {
				slot.Style(s.Padding(12, 20, 0, 20))
			}
			slot.Children(func() {
				feedback.Alert(alertMsg, feedback.AlertProps{Type: feedback.Error})
			})
		})
	}
	scrollStyle := []s.Attr{s.Width(s.Fill)}
	if inWindow {
		scrollStyle = append(scrollStyle, s.Grow(1), s.MinHeight(s.Px(0)))
	} else {
		scrollStyle = append(scrollStyle, a9BodyMaxHeight(w, 430, 160, 210, alertShows))
	}
	layout.ScrollArea(layout.ScrollAreaProps{}, func() {
		padTop, padRight, padBottom, padLeft := float32(4), float32(14), float32(6), float32(2)
		if inWindow {
			padTop, padRight, padBottom, padLeft = 16, 20, 16, 20
		}
		ui.Column().Style(s.Width(s.Fill), s.Gap(14), s.Padding(padTop, padRight, padBottom, padLeft)).Children(body)
	}).Style(scrollStyle...).Key(scrollKey)

	if inWindow {
		a9DividerLine()
		ui.Row().Style(s.Width(s.Fill), s.NoShrink(true), a9ContainerBgStyle(), s.Padding(12, 20), s.Align(s.Center), s.Justify(s.End), s.Gap(8)).Children(footer)
	} else {
		ui.Row().Style(s.Width(s.Fill), s.NoShrink(true), s.Padding(6, 0, 0, 0), s.Align(s.Center), s.Justify(s.End), s.Gap(8)).Children(footer)
	}
}

func (a *app) renderAddConfigCancel(w *windowSignals, f *modalFormSignals) {
	ui.Show(f.cfgBusy.Get, func() {
		feedback.Spin(feedback.SpinProps{Size: theme.Small}, nil).Style(s.AlignSelf(s.Center))
	})
	action.Button(trFunc(w)("取消"), action.ButtonProps{Variant: action.Default}).OnClick(a.closeAddConfigModal)
}

func (a *app) renderAddConfigFormBody(w *windowSignals, f *modalFormSignals, inWindow bool) {
	// Only the fallback sheet needs the inline title: the independent config
	// window already draws it in its own title bar, so rendering it here too
	// stacked a duplicate heading.
	if !inWindow {
		curTitle := func() string { return addConfigFormTitle(string(w.appearance.resolvedLang.Peek()), f.cfgTab.Get()) }
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Padding(0, 0, 4, 0)).Children(func() {
			ui.Text(curTitle).Style(s.FontSize(15), s.FontWeight(600), a9HeadingTextStyle(), s.Grow(1), s.SingleLine(true))
		})
	}
	ui.Dynamic(func() {
		switch f.cfgTab.Get() {
		case 0:
			a.renderAddRemoteForm(w, f, inWindow)
		case 1:
			a.renderAddLocalPasteForm(w, f, inWindow)
		case 2:
			a.renderAddBlankForm(w, f, inWindow)
		case 3:
			a.renderAddMergeForm(w, f, inWindow)
		case 4:
			a.renderAddXtreamForm(w, f, inWindow)
		case 5:
			a.renderAddStalkerForm(w, f, inWindow)
		}
	})
}

func (a *app) mountConfigFallbackSheet(w *windowSignals, f *modalFormSignals, modalKey string, open *ui.Signal[bool], canDismiss func() bool, onClose func(), renderBody func()) {
	dismiss := func() {
		if canDismiss != nil && !canDismiss() {
			return
		}
		if onClose != nil {
			onClose()
		}
	}
	ui.Show(func() bool { return !f.configWindowPresent.Get() && open.Get() }, func() {
		ui.Overlay(func() {
			ui.Column().Style(
				s.Position(s.Absolute),
				s.Top(0), s.Right(0), s.Bottom(0), s.Left(0),
				s.Align(s.Center),
				s.Justify(s.Center),
			).Modal().OverlayShortcut(0, ui.KeyEscape, dismiss).Children(func() {
				panel := ui.Column().Key(modalKey).Role(ui.RoleDialog).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
					return s.Of(
						s.Background(tk.BgElevated),
						s.BorderWidth(1),
						s.BorderColor(tk.Border),
						s.Radius(tk.BorderRadiusLG),
						s.Padding(18, 20),
						s.MinWidth(280),
						s.MaxWidth(s.Percent(92)),
						s.Gap(12),
					)
				})).OnPressOutside(dismiss)
				panel.Children(func() {
					ui.Shortcut(ui.Cmd, ui.KeyEnter, a.submitConfigForm)
					ui.DynamicOn(func() string { return string(w.appearance.resolvedLang.Get()) }, func(string) {
						ui.Column().Style(a9ClampedWidth(w, 620, 460, 64), s.Gap(10)).Children(renderBody)
					})
				})
			})
		})
	})
}

func (a *app) mountAddConfigFallback(w *windowSignals, f *modalFormSignals) {
	a.mountConfigFallbackSheet(w, f, "modal-add-cfg", w.modal.addConfigOpen, func() bool {
		return !a.addModalBusy
	}, a.closeAddConfigModal, func() {
		a.renderAddConfigFormBody(w, f, false)
	})
}

func (a *app) mountEditConfigFallback(w *windowSignals, f *modalFormSignals) {
	a.mountConfigFallbackSheet(w, f, "modal-edit-cfg", w.modal.editConfigOpen, nil, a.closeEditConfigModal, func() {
		a.renderEditConfigFormBody(w, f, false)
	})
}

// renderAddConfigModal mounts the fallback Add Config sheet for a standalone view.
func (a *app) renderAddConfigModal() {
	a.standaloneModalWindow(func(w *windowSignals, f *modalFormSignals) {
		a.mountAddConfigFallback(w, f)
	})
}

// renderEditConfigModal mounts the fallback Edit Config sheet for a standalone view.
func (a *app) renderEditConfigModal() {
	a.standaloneModalWindow(func(w *windowSignals, f *modalFormSignals) {
		a.mountEditConfigFallback(w, f)
	})
}

func cfgErrMatches(w *windowSignals, errSig *ui.Signal[string], keys ...string) func() bool {
	return func() bool {
		msg := errSig.Get()
		if msg == "" {
			return false
		}
		lang := w.appearance.resolvedLang.Get()
		for _, k := range keys {
			if msg == i18n.TForLang(lang, k) {
				return true
			}
		}
		return false
	}
}

func errTextWhen(errSig *ui.Signal[string], cond func() bool) func() string {
	return func() string {
		if cond() {
			return errSig.Get()
		}
		return ""
	}
}

func (a *app) cfgBannerExcluding(w *windowSignals, f *modalFormSignals, excluded ...func() bool) func() string {
	return func() string {
		msg := f.cfgError.Get()
		if msg == "" || a.cfgErrorShowsAdvanced(w, f) {
			return ""
		}
		for _, fn := range excluded {
			if fn() {
				return ""
			}
		}
		return msg
	}
}

func (a *app) renderAddConfigPrimaryFooter(w *windowSignals, f *modalFormSignals, busyKey, idleKey string, onSubmit func()) {
	a.renderAddConfigCancel(w, f)
	lbl := func() string {
		if f.cfgBusy.Get() {
			return i18n.TForLang(w.appearance.resolvedLang.Get(), busyKey)
		}
		return i18n.TForLang(w.appearance.resolvedLang.Get(), idleKey)
	}
	lobeButton(lbl, action.ButtonProps{Variant: action.Primary}, f.cfgBusy.Get).OnClick(onSubmit)
}

func (a *app) commitAddModalPreparedConfig(
	epoch uint64, myGen, submitSeq uint64,
	prepared *store.PreparedConfigSave, deps map[string]store.ExpectedDepState,
	rebindProxy bool, conflictKey string, noticeFn func(*model.Config) string,
) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	finishSubmit := func() { a.endAddConfigSubmit(submitSeq) }
	if rebindProxy {
		a.rebindPreparedConfigProxy(prepared)
	}
	activate := a.activeConfigID == ""
	a.commitPreparedNewConfigForEpochWithActivate(epoch, prepared, deps, activate, a.uiCompletion(changeModal|changeCatalog|changeNotices), func(saved *model.Config) {
		if a.addModalOpen && a.addModalGen == myGen {
			a.closeAddConfigModal()
		}
		finishSubmit()
		a.setNotice(noticeFn(saved), false)
	}, func(saveErr error) {
		finishSubmit()
		if a.addModalOpen && a.addModalGen == myGen {
			a.addModalBusy = false
			if conflictKey != "" && errors.Is(saveErr, store.ErrConfigConflict) {
				a.formError = tr(conflictKey)
			} else {
				a.formError = tr("保存失败：") + saveErr.Error()
			}
		}
	})
}

func (a *app) submitRefreshedAddConfig(draft *model.Config, failPrefix string, noticeFn func(*model.Config) string) {
	a.applyFormOptionsToConfig(draft, true)
	explicitHeaders := draft.Headers
	client, clientErr := a.httpClientForConfig(draft)
	if clientErr != nil {
		a.formError = scrubModalErrorCredentials(clientErr.Error())
		return
	}
	reqCtx := a.addConfigRequestContext()
	myGen, seq, epoch := a.addModalGen, a.nextConfigSeq(), a.storeEpoch.Load()
	submitSeq := a.beginAddConfigSubmit()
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
		a.dispatchUI(changeModal|changeCatalog|changeNotices, func() {
			if a.addModalGen != myGen || !a.addModalOpen || !a.addSubmitOwnsForm(submitSeq, epoch) {
				return
			}
			if err != nil {
				a.addModalBusy = false
				a.endAddConfigSubmit(submitSeq)
				a.formError = failPrefix + scrubModalErrorCredentials(err.Error())
				return
			}
			a.commitAddModalPreparedConfig(epoch, myGen, submitSeq, prepared, nil, true, "", noticeFn)
		})
	}()
}

func (a *app) renderAddRemoteForm(w *windowSignals, f *modalFormSignals, inWindow bool) {
	tr := trFunc(w)
	langNow := func(key string) string { return i18n.TForLang(w.appearance.resolvedLang.Peek(), key) }
	t := func(key string) string { return i18n.TForLang(w.appearance.resolvedLang.Peek(), key) }
	urlBad := cfgErrMatches(w, f.cfgError, "请输入有效的 http:// 或 https:// 订阅地址")
	banner := a.cfgBannerExcluding(w, f, urlBad)

	a.renderConfigFormShellWithAlert(w, f, "add-remote-scroll", inWindow, banner, func() {
		configFormColumns(func() {
			ui.Field(langNow("订阅地址 *"), func() {
				ui.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Center)).Children(func() {
					ui.Column().Style(s.Grow(1), s.MinWidth(s.Px(0))).Children(func() {
						lobeInput(f.url, tr("支持 M3U / TXT 远程地址"), f.cfgBusy.Get, urlBad).
							OnChange(func() {
								a.addSetString(f, f.url, &a.formURL)
								a.invalidateAddLinkProbe()
								a.publishUI(changeModal)
							}).
							OnSubmit(func() {
								if !f.cfgBusy.Get() {
									a.submitRemoteConfig()
								}
							})
					})
					lobeButton(tr("检测链接"), action.ButtonProps{Variant: action.Default, Size: theme.Middle},
						func() bool { return f.cfgBusy.Get() || f.probeChecking.Get() }).
						OnClick(a.detectRemoteLinkAsync)
				})
			}).Error(errTextWhen(f.cfgError, urlBad))

			ui.Show(f.probeChecking.Get, func() {
				ui.Text(tr("正在检测链接...")).Style(s.FontSize(12), a9DescriptionTextStyle(), s.SingleLine(true))
			})
			filledNoticeBlock := func(children func()) {
				layout.Block(layout.BlockProps{Variant: layout.BlockFilled}).
					Style(s.Width(s.Fill), s.Padding(8, 10)).Children(children)
			}
			ui.Show(func() bool { return f.probeKind.Get() == source.SniffOutcomeSingleStream }, func() {
				filledNoticeBlock(func() {
					ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
						ui.Text(tr("该链接是单个直播流，不是订阅播放列表")).Style(s.FontSize(12), a9PrimaryTextStyle(), s.SingleLine(true))
						ui.Show(func() bool { return f.probeDetail.Get() != "" }, func() {
							ui.Text(func() string {
								return i18n.TranslateSniffDetail(string(w.appearance.resolvedLang.Get()), f.probeDetail.Get())
							}).Style(s.FontSize(11), a9DescriptionTextStyle(), s.SingleLine(true))
						})
						ui.Row().Style(s.Width(s.Fill), s.Justify(s.End), s.Gap(8), s.Wrap(true)).Children(func() {
							action.Button(tr("立即播放"), action.ButtonProps{Variant: action.Default, Size: theme.Small}).OnClick(a.playSmartSingleStream)
							lobeButton(tr("存为单频道配置"), action.ButtonProps{Variant: action.Primary, Size: theme.Small}, f.cfgBusy.Get).OnClick(a.saveSmartSingleStreamConfig)
							lobeButton(tr("继续按订阅添加"), action.ButtonProps{Variant: action.Text, Size: theme.Small}, f.cfgBusy.Get).OnClick(a.submitRemoteConfigAsSubscription)
						})
					})
				})
			})
			ui.Show(func() bool { return f.probeKind.Get() == source.SniffOutcomePlaylist }, func() {
				filledNoticeBlock(func() {
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
						ui.Text(tr("检测到订阅播放列表，可直接保存")).Style(s.FontSize(12), a9PrimaryTextStyle(), s.Grow(1))
						ui.Show(func() bool { return f.probeDetail.Get() != "" }, func() {
							ui.Text(func() string {
								return i18n.TranslateSniffDetail(string(w.appearance.resolvedLang.Get()), f.probeDetail.Get())
							}).Style(s.FontSize(11), a9DescriptionTextStyle(), s.SingleLine(true), s.NoShrink(true))
						})
					})
				})
			})

			detectionShown := func(kind source.URLKind) func() bool {
				return func() bool {
					return f.probeURL.Get() == "" && strings.TrimSpace(f.url.Get()) != "" && !f.cfgBusy.Get() && f.detKind.Get() == kind
				}
			}
			renderXtreamDetect := func(kind source.URLKind, copyKey string, extraBtn func()) {
				ui.Show(detectionShown(kind), func() {
					filledNoticeBlock(func() {
						ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8), s.Wrap(true)).Children(func() {
							ui.Text(tr(copyKey)).Style(s.FontSize(12), a9PrimaryTextStyle(), s.Grow(1))
							action.Button(tr("转换为 Xtream（获取全部频道）"), action.ButtonProps{Variant: action.Default, Size: theme.Small}).
								OnClick(func() { a.convertAddFormToXtream(f.url.Peek()) })
							extraBtn()
						})
					})
				})
			}
			renderXtreamDetect(source.URLKindXtreamList, "检测到 Xtream Codes 配置", func() {
				lobeButton(tr("仍按订阅添加"), action.ButtonProps{Variant: action.Text, Size: theme.Small}, f.cfgBusy.Get).
					OnClick(a.submitRemoteConfigAsSubscription)
			})
			renderXtreamDetect(source.URLKindXtreamChannel, "检测到 Xtream Codes 频道地址", func() {
				action.Button(tr("不转换"), action.ButtonProps{Variant: action.Text, Size: theme.Small}).OnClick(func() {
					a.setAddLinkProbe(modalLinkProbe{url: strings.TrimSpace(a.formURL)})
					a.publishUI(changeModal)
				})
			})
			ui.Show(func() bool {
				return detectionShown(source.URLKindSingleChannel)() && m3u.IsSupportedStreamURL(strings.TrimSpace(f.url.Get()))
			}, func() {
				filledNoticeBlock(func() {
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
						ui.Text(tr("检测到单频道地址")).Style(s.FontSize(12), a9PrimaryTextStyle(), s.Grow(1))
						action.Button(tr("存为空白配置"), action.ButtonProps{Variant: action.Default, Size: theme.Small}).OnClick(func() {
							defer a.publishUI(changeModal | changeNotices)
							if !a.validateAddConfigEPGURL() || !a.validateAddConfigHeaders() {
								return
							}
							rawStream := strings.TrimSpace(a.formURL)
							if !m3u.IsSupportedStreamURL(rawStream) {
								a.formError = t("请输入有效的直播流地址（请检查协议和端口）")
								return
							}
							title := strings.TrimSpace(a.formTitle)
							if title == "" {
								title = source.DetectURL(rawStream).Title
							}
							ch := model.Channel{model.KeyName: title, model.KeyURL: rawStream}
							cfg := source.NewBlankConfig(title, &ch)
							a.applyFormOptionsToConfig(cfg, true)
							if err := a.saveAndActivateConfig(cfg, false); err != nil {
								a.formError = t("保存失败：") + err.Error()
								return
							}
							a.closeAddConfigModal()
							prefix := t("已添加空白配置「")
							a.setNotice(prefix+cfg.DisplayTitle()+playerClosingQuote(prefix), false)
						})
					})
				})
			})

			ui.Field(langNow("配置名称"), func() {
				lobeInput(f.title, tr("留空自动命名"), f.cfgBusy.Get, staticBool(false)).
					OnChange(func() { a.addSetString(f, f.title, &a.formTitle) })
			})
		}, func() {
			a.renderConfigDisplaySwitches(w, f, "add-rem", true, true, true, f.cfgBusy.Get)
		})
		a.renderConfigAdvancedSection(w, f, "add-rem", f.advancedOpen, true, true, f.cfgBusy.Get, false)
	}, func() {
		a.renderAddConfigPrimaryFooter(w, f, "正在验证...", "保存", a.submitRemoteConfig)
	})
}

func (a *app) renderAddLocalPasteForm(w *windowSignals, f *modalFormSignals, inWindow bool) {
	tr := trFunc(w)
	langNow := func(key string) string { return i18n.TForLang(w.appearance.resolvedLang.Peek(), key) }
	epgErr := func() string { return validateOptionalEPGURL(f.epgURL.Get()) }
	a.renderConfigFormShell(w, f, "add-local-scroll", inWindow, func() {
		layout.Block(layout.BlockProps{Variant: layout.BlockOutlined}).
			Style(s.Width(s.Fill), a9RadiusLGStyle(), s.Padding(16, 18), s.Gap(12)).Children(func() {
			ui.Field(langNow("配置名称"), func() {
				lobeInput(f.title, tr("例如：本地直播源"), f.cfgBusy.Get, staticBool(false)).
					OnChange(func() { a.addSetString(f, f.title, &a.formTitle) })
			})
			ui.Field(langNow("M3U / TXT 内容"), func() {
				lobeTextArea(f.pasteText, tr("#EXTM3U\n#EXTINF:-1,CCTV-1\nhttp://..."), 6, 10, f.cfgBusy.Get,
					func() bool { return f.cfgError.Get() != "" }).
					OnChange(func() { a.addSetString(f, f.pasteText, &a.formPasteText) })
			}).Error(f.cfgError)
			ui.Field(langNow("专属 EPG 地址"), func() {
				lobeInput(f.epgURL, staticStr("https://..."), f.cfgBusy.Get, func() bool { return epgErr() != "" }).
					OnChange(func() { a.addSetString(f, f.epgURL, &a.formEPGURL) })
			}).Error(func() string {
				if key := epgErr(); key != "" {
					return i18n.TForLang(w.appearance.resolvedLang.Get(), key)
				}
				return ""
			})
		})
	}, func() {
		lobeButton(tr("选择本地文件..."), action.ButtonProps{Variant: action.Default}, f.cfgBusy.Get).
			OnClick(func() {
				if validateOptionalEPGURL(a.formEPGURL) == "" {
					a.importLocalFileDialogAsync(true)
				}
			})
		ui.Spacer()
		a.renderAddConfigPrimaryFooter(w, f, "正在解析...", "导入", a.submitLocalPasteConfig)
	})
}

func (a *app) submitLocalPasteConfig() {
	defer a.publishUI(changeModal | changeCatalog | changeNotices)
	if a.addConfigSubmitBlocked() || validateOptionalEPGURL(a.formEPGURL) != "" || !a.validateAddConfigHeaders() {
		return
	}
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	raw := a.formPasteText
	if strings.TrimSpace(raw) == "" {
		a.formError = tr("请粘贴 M3U/TXT 内容或点击选择本地文件")
		return
	}
	title, epgURL := a.formTitle, strings.TrimSpace(a.formEPGURL)
	myGen, seq, epoch := a.addModalGen, a.nextConfigSeq(), a.storeEpoch.Load()
	submitSeq := a.beginAddConfigSubmit()
	a.formError = ""
	a.addModalBusy = true

	go func() {
		cfg, parseErr := source.ImportLocalBytes(title, []byte(raw))
		var prepared *store.PreparedConfigSave
		if parseErr == nil {
			cfg.ID, cfg.EPGURL, cfg.Seq, cfg.Selected = store.NewID("cfg"), epgURL, seq, true
			prepared, parseErr = store.PrepareConfigSaveNormalized(cfg)
		}
		a.dispatchUI(changeModal|changeCatalog|changeNotices, func() {
			if a.addModalGen != myGen || !a.addModalOpen || !a.addSubmitOwnsForm(submitSeq, epoch) {
				return
			}
			if parseErr != nil {
				a.addModalBusy = false
				a.endAddConfigSubmit(submitSeq)
				a.formError = scrubModalErrorCredentials(parseErr.Error())
				return
			}
			a.commitAddModalPreparedConfig(epoch, myGen, submitSeq, prepared, nil, false, "", func(saved *model.Config) string {
				return fmt.Sprintf(tr("已导入本地配置「%s」（%d 个频道）"), saved.DisplayTitle(), saved.ChannelCount)
			})
		})
	}()
}

func (a *app) renderAddBlankForm(w *windowSignals, f *modalFormSignals, inWindow bool) {
	tr := trFunc(w)
	langNow := func(key string) string { return i18n.TForLang(w.appearance.resolvedLang.Peek(), key) }
	titleBad := cfgErrMatches(w, f.cfgError, "配置名称不能为空")
	a.renderConfigFormShellWithAlert(w, f, "add-blank-scroll", inWindow, a.cfgBannerExcluding(w, f, titleBad), func() {
		configFormColumns(func() {
			ui.Field(langNow("配置名称 *"), func() {
				lobeInput(f.title, tr("例如：自建频道"), staticBool(false), titleBad).
					OnChange(func() { a.addSetString(f, f.title, &a.formTitle) })
			}).Error(errTextWhen(f.cfgError, titleBad))
		}, func() {
			a.renderConfigDisplaySwitches(w, f, "add-blk", false, true, true, staticBool(false))
		})
		a.renderConfigAdvancedSection(w, f, "add-blk", f.advancedOpen, false, true, staticBool(false), false)
	}, func() {
		a.renderAddConfigCancel(w, f)
		action.Button(tr("创建"), action.ButtonProps{Variant: action.Primary}).OnClick(a.submitBlankConfig)
	})
}

func (a *app) submitBlankConfig() {
	defer a.publishUI(changeModal | changeCatalog | changeNotices)
	if !a.validateAddConfigEPGURL() || !a.validateAddConfigHeaders() {
		return
	}
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	cfg := source.NewBlankConfig(a.formTitle, nil)
	a.applyFormOptionsToConfig(cfg, true)
	if err := a.saveAndActivateConfig(cfg, false); err != nil {
		a.formError = err.Error()
		return
	}
	a.closeAddConfigModal()
	prefix := tr("已创建空白配置「")
	a.setNotice(prefix+cfg.DisplayTitle()+playerClosingQuote(prefix), false)
}

func (a *app) renderAddMergeForm(w *windowSignals, f *modalFormSignals, inWindow bool) {
	tr := trFunc(w)
	langNow := func(key string) string { return i18n.TForLang(w.appearance.resolvedLang.Peek(), key) }
	sourceBad := cfgErrMatches(w, f.cfgError, "请至少选择一个配置进行聚合", "所选来源配置在聚合期间已变更、归档或删除，请重试")
	a.renderConfigFormShellWithAlert(w, f, "add-merge-scroll", inWindow, a.cfgBannerExcluding(w, f, sourceBad), func() {
		configFormColumns(func() {
			ui.Field(langNow("配置名称"), func() {
				lobeInput(f.title, tr("例如：聚合配置"), f.cfgBusy.Get, staticBool(false)).
					OnChange(func() { a.addSetString(f, f.title, &a.formTitle) })
			})
			a.renderMergeSourcePicker(w, f, "merge-src", langNow("选择要聚合的配置（按选择顺序优先）"), errTextWhen(f.cfgError, sourceBad), f.cfgBusy.Get)
		}, func() {
			a.renderConfigDisplaySwitches(w, f, "add-mrg", true, true, true, f.cfgBusy.Get)
		})
		a.renderConfigAdvancedSection(w, f, "add-mrg", f.advancedOpen, false, false, f.cfgBusy.Get, false)
	}, func() {
		a.renderAddConfigPrimaryFooter(w, f, "正在聚合...", "保存", a.submitMergeConfigAsync)
	})
}

func isMergeSourceAvailable(cfg *model.Config, excludeID string) bool {
	return cfg != nil && cfg.ID != excludeID && !cfg.Archive && cfg.Type != model.ConfigTypeMerge
}

func mergeSourceAvailableForEdit(cfg, merge *model.Config) bool {
	if merge == nil {
		return isMergeSourceAvailable(cfg, "")
	}
	return isMergeSourceAvailable(cfg, merge.ID) ||
		(cfg != nil && cfg.Archive && cfg.Type != model.ConfigTypeMerge && slices.Contains(merge.MergeSourceIDs, cfg.ID))
}

func (a *app) pruneMergeSelection(selected []string, excludeID string) []string {
	if len(selected) == 0 {
		return selected
	}
	available := make(map[string]bool, len(a.configs))
	merge := a.findConfigByID(excludeID)
	for _, cfg := range a.configs {
		if mergeSourceAvailableForEdit(cfg, merge) {
			available[cfg.ID] = true
		}
	}
	return slices.DeleteFunc(selected, func(id string) bool {
		if !available[id] {
			return true
		}
		delete(available, id)
		return false
	})
}

// cfgErrorShowsAdvanced reports whether the form error is rendered by the
// expanded advanced card rather than the pinned banner.
func (a *app) cfgErrorShowsAdvanced(w *windowSignals, f *modalFormSignals) bool {
	msg := f.cfgError.Get()
	if msg == "" || !f.advancedOpen.Get() {
		return false
	}
	lang := string(w.appearance.resolvedLang.Get())
	return msg == i18n.T(lang, "专属 EPG 地址必须为有效的 http:// 或 https:// 地址") ||
		msg == i18n.T(lang, "自定义请求头 (每行 Key: Value)")
}

func (a *app) commitMergeSelection(f *modalFormSignals, sel []string) {
	f.mergeSelected.Set(sel)
	if f.cfgMode.Peek() == 2 {
		a.editCfgMergeSelectedIDs = sel
		a.clearFormError(&a.editCfgError)
		return
	}
	a.mergeSelectedIDs = sel
	a.clearFormError(&a.formError)
}

func (a *app) setMergeSelected(f *modalFormSignals, id string, on bool) {
	sel := slices.Clone(f.mergeSelected.Peek())
	if on {
		if !slices.Contains(sel, id) {
			sel = append(sel, id)
		}
	} else {
		sel = slices.DeleteFunc(sel, func(x string) bool { return x == id })
	}
	a.commitMergeSelection(f, sel)
}

func (a *app) moveMergeSelected(f *modalFormSignals, id string, delta int) {
	sel := slices.Clone(f.mergeSelected.Peek())
	idx := slices.Index(sel, id)
	if next := idx + delta; idx >= 0 && next >= 0 && next < len(sel) {
		sel[idx], sel[next] = sel[next], sel[idx]
		a.commitMergeSelection(f, sel)
	}
}

// renderMergeSourcePicker renders the ordered multi-select of configs a merge
// config aggregates.
func (a *app) renderMergeSourcePicker(w *windowSignals, f *modalFormSignals, key, label string, message func() string, disabled func() bool) {
	tr := trFunc(w)
	ui.Field(label, func() {
		ui.Column().Style(s.Width(s.Fill), s.MinWidth(s.Px(0)), s.Gap(6)).Children(func() {
			field.SearchBar(f.mergeQuery, field.SearchBarProps{
				PlaceholderText: tr("搜索来源配置"),
				Variant:         field.InputOutlined,
				Size:            theme.Small,
			}).Label(tr("搜索来源配置")).Disabled(disabled).OnChange(func() {
				a.mergeSearchQuery = f.mergeQuery.Peek()
			})

			list := layout.Block(layout.BlockProps{Variant: layout.BlockFilled}).
				Style(s.Width(s.Fill), a9RadiusStyle(), s.Overflow(s.Clip))
			if message != nil {
				// theme.Style keeps async merge-conflict callbacks off
				// the shared token helper, which panics outside a window.
				list.Style(theme.Style(func(tk *theme.Tokens) s.Attr {
					if message() != "" {
						return s.Of(s.BorderWidth(1), s.BorderColor(tk.Error))
					}
					return s.Attr{}
				}))
			}
			list.Children(func() {
				layout.ScrollArea(layout.ScrollAreaProps{}, func() {
					ui.Column().Style(s.Width(s.Fill), s.MinWidth(s.Px(0)), s.Padding(8, 10), s.Gap(6)).Children(func() {
						ui.Show(func() bool { return len(f.mergeView.Get()) == 0 }, func() {
							empty := func() string {
								if len(f.mergeItems.Get()) > 0 {
									return i18n.TForLang(w.appearance.resolvedLang.Get(), "未找到匹配的配置")
								}
								return i18n.TForLang(w.appearance.resolvedLang.Get(), "暂无可聚合的非归档配置")
							}
							ui.Text(empty).Style(s.FontSize(12), a9DescriptionTextStyle())
						})
						ui.For(f.mergeView, func(it mergeSourceItem) string { return it.id }, func(it mergeSourceItem) {
							a.renderMergeSourceRow(w, f, key, it, disabled)
						})
					})
				}).Style(s.Width(s.Fill), s.Height(150))
			})
			if message != nil {
				ui.Show(func() bool { return message() != "" }, func() {
					ui.Text(message).Style(s.FontSize(12), a9ErrorTextStyle()).Role(ui.RoleStatus)
				})
			}
		})
	})
}

func (a *app) renderMergeSourceRow(w *windowSignals, f *modalFormSignals, key string, it mergeSourceItem, disabled func() bool) {
	tr := trFunc(w)
	_, initSelected := f.mergeSelectedIdx.Peek()[it.id]
	checked := ui.NewSignal(initSelected)
	rowLabel := func() string {
		idxMap := f.mergeSelectedIdx.Get()
		base := fmt.Sprintf(i18n.TForLang(w.appearance.resolvedLang.Get(), "%s（%d 频道）"), it.label, it.count)
		if idx, ok := idxMap[it.id]; ok {
			return fmt.Sprintf("[%d] %s", idx+1, base)
		}
		return base
	}
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(4)).Children(func() {
		cb := choice.Checkbox(checked, rowLabel, choice.CheckboxProps{}).Style(s.Width(s.Fill)).Label(rowLabel)
		cb.Disabled(disabled)
		cb.OnChange(func() { a.setMergeSelected(f, it.id, checked.Peek()) })
		// A conflict reload or a switch to another merge config reseeds
		// mergeSelected outside this row; follow it so the box never shows a
		// selection the order no longer holds.
		ui.Watch(func() bool {
			_, ok := f.mergeSelectedIdx.Get()[it.id]
			return ok
		}, func(selected, _ bool) {
			checked.Set(selected)
		})
		ui.Show(func() bool {
			idxMap := f.mergeSelectedIdx.Get()
			_, ok := idxMap[it.id]
			return ok && len(idxMap) > 1
		}, func() {
			lobeStyledActionIcon(lucide.ArrowUp(), action.ActionIconProps{
				Variant:   action.ActionIconBorderless,
				Size:      theme.Small,
				TitleText: tr("上移"),
			}, func() bool {
				idx, ok := f.mergeSelectedIdx.Get()[it.id]
				return disabled() || !ok || idx <= 0
			}).Style(s.NoShrink(true)).OnClick(func() { a.moveMergeSelected(f, it.id, -1) })
			lobeStyledActionIcon(lucide.ArrowDown(), action.ActionIconProps{
				Variant:   action.ActionIconBorderless,
				Size:      theme.Small,
				TitleText: tr("下移"),
			}, func() bool {
				idxMap := f.mergeSelectedIdx.Get()
				idx, ok := idxMap[it.id]
				return disabled() || !ok || idx >= len(idxMap)-1
			}).Style(s.NoShrink(true)).OnClick(func() { a.moveMergeSelected(f, it.id, 1) })
		})
	})
}

// resolveNamedProxyChoice clears a dangling named-proxy ID so the config falls back to global proxy.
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

func (a *app) rebindPreparedConfigProxy(prepared *store.PreparedConfigSave) {
	if prepared != nil && prepared.Config != nil {
		prepared.Config.ProxyID = a.resolveNamedProxyChoice(prepared.Config.ProxyID)
	}
}

func (a *app) validateAddConfigEPGURL() bool {
	raw := strings.TrimSpace(a.formEPGURL)
	if raw == "" || m3u.IsValidHTTPURL(raw) {
		return true
	}
	a.formError = a.locText("专属 EPG 地址必须为有效的 http:// 或 https:// 地址")
	a.formAdvancedOpen = true
	return false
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
	// Validation errors (no source chosen, invalid EPG/headers) and the busy
	// latch must reach the sheet on this same frame, as every other submit does.
	defer a.publishUI(changeModal)
	if a.addConfigSubmitBlocked() {
		return
	}
	a.mergeSelectedIDs = a.pruneMergeSelection(a.mergeSelectedIDs, "")
	if !a.validateAddConfigEPGURL() || !a.validateAddConfigHeaders() {
		return
	}
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	if len(a.mergeSelectedIDs) == 0 {
		a.formError = tr("请至少选择一个配置进行聚合")
		return
	}
	title := a.formTitle
	selectedIDs := slices.Clone(a.mergeSelectedIDs)
	myGen := a.addModalGen
	seq := a.nextConfigSeq()
	srcSnaps := make([]*model.Config, 0, len(selectedIDs))
	startDepRevs := make(map[string]uint64, len(selectedIDs))
	for _, id := range selectedIDs {
		c := a.findConfigByID(id)
		srcSnaps = append(srcSnaps, shallowCloneConfig(c))
		startDepRevs[id] = a.configRevs[id]
	}
	// Capture display/header options on UI thread before launching worker goroutine.
	optDraft := &model.Config{Type: model.ConfigTypeMerge}
	a.applyFormOptionsToConfig(optDraft, false)

	// Supersede any standalone link probe and own the form's busy flag for this import.
	epoch := a.storeEpoch.Load()
	submitSeq := a.beginAddConfigSubmit()
	finishSubmit := func() { a.endAddConfigSubmit(submitSeq) }
	a.formError = ""
	a.addModalBusy = true
	st := a.store

	if st != nil {
		if !a.beginStoreWrite() {
			a.addModalBusy = false
			finishSubmit()
			return
		}
	}
	go func() {
		var buildErr error
		if st != nil {
			defer a.endStoreWrite()
			buildErr = func() error {
				a.storeRestoreMu.RLock()
				defer a.storeRestoreMu.RUnlock()
				if a.storeEpoch.Load() != epoch || a.storeRestorePending.Load() {
					return store.ErrConfigConflict
				}
				for i, s := range srcSnaps {
					// Cold-start members can have a current revision but no channels in memory.
					// Load the full rows and pin the revisions read here in the save CAS.
					fresh, err := st.GetConfig(s.ID)
					if errors.Is(err, sql.ErrNoRows) {
						return store.ErrConfigConflict
					}
					if err != nil {
						return err
					}
					if fresh.Archive || fresh.Type == model.ConfigTypeMerge {
						return store.ErrConfigConflict
					}
					srcSnaps[i] = fresh
				}
				return nil
			}()
		}
		var cfg *model.Config
		var prepared *store.PreparedConfigSave
		var expectedDeps map[string]store.ExpectedDepState
		if buildErr == nil {
			expectedDeps = make(map[string]store.ExpectedDepState, len(srcSnaps))
			for _, s := range srcSnaps {
				if st != nil {
					s.NormalizeDefaults()
				}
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
		a.dispatchUI(changeModal|changeCatalog|changeNotices, func() {
			seq, submitting := a.addLinkProbeOwner()
			if a.addModalGen != myGen || !a.addModalOpen || seq != submitSeq || !submitting {
				return
			}
			stale := a.storeEpoch.Load() != epoch
			if buildErr != nil || stale {
				a.addModalBusy = false
				finishSubmit()
				if errors.Is(buildErr, store.ErrConfigConflict) || stale {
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
					finishSubmit()
					a.formError = tr("所选来源配置在聚合期间已变更、归档或删除，请重试")
					return
				}
			}
			a.commitAddModalPreparedConfig(epoch, myGen, submitSeq, prepared, expectedDeps, false, "所选来源配置在聚合期间已变更、归档或删除，请重试", func(saved *model.Config) string {
				return fmt.Sprintf(tr("已创建聚合配置「%s」（%d 个频道）"), saved.DisplayTitle(), saved.ChannelCount)
			})
		})
	}()
}

func (a *app) renderAddXtreamForm(w *windowSignals, f *modalFormSignals, inWindow bool) {
	tr := trFunc(w)
	langNow := func(key string) string { return i18n.TForLang(w.appearance.resolvedLang.Peek(), key) }
	urlBad := cfgErrMatches(w, f.cfgError, "请输入有效的 http:// 或 https:// 服务地址")
	missing := cfgErrMatches(w, f.cfgError, "请完整填写服务地址、用户名和密码")
	urlInvalid := func() bool { return urlBad() || missing() && strings.TrimSpace(f.url.Get()) == "" }
	userMissing := func() bool { return missing() && strings.TrimSpace(f.username.Get()) == "" }
	passMissing := func() bool { return missing() && strings.TrimSpace(f.password.Get()) == "" }
	onSub := func() {
		if !f.cfgBusy.Get() {
			a.submitXtreamConfig()
		}
	}
	a.renderConfigFormShellWithAlert(w, f, "add-xt-scroll", inWindow, a.cfgBannerExcluding(w, f, urlBad), func() {
		configFormColumns(func() {
			ui.Field(langNow("服务地址 *"), func() {
				lobeInput(f.url, tr("http://域名或IP:端口"), f.cfgBusy.Get, urlInvalid).
					OnChange(func() { a.addSetString(f, f.url, &a.formURL) }).OnSubmit(onSub)
			}).Invalid(urlInvalid).Error(errTextWhen(f.cfgError, urlBad))
			configFormFieldRow(w, func() {
				ui.Field(langNow("用户名 *"), func() {
					lobeInput(f.username, staticStr("username"), f.cfgBusy.Get, userMissing).
						OnChange(func() { a.addSetString(f, f.username, &a.formUsername) }).OnSubmit(onSub)
				}).Invalid(userMissing)
			}, func() {
				ui.Field(langNow("密码 *"), func() {
					lobePasswordInput(f.password, staticStr("password"), f.cfgBusy.Get, passMissing).
						OnChange(func() { a.addSetString(f, f.password, &a.formPassword) }).OnSubmit(onSub)
				}).Invalid(passMissing)
			})
			ui.Field(langNow("配置名称"), func() {
				lobeInput(f.title, tr("可选"), f.cfgBusy.Get, staticBool(false)).
					OnChange(func() { a.addSetString(f, f.title, &a.formTitle) })
			})
		}, func() {
			a.renderConfigDisplaySwitches(w, f, "add-xt", true, true, true, f.cfgBusy.Get)
		})
		a.renderConfigAdvancedSection(w, f, "add-xt", f.advancedOpen, true, true, f.cfgBusy.Get, false)
	}, func() {
		a.renderAddConfigPrimaryFooter(w, f, "正在连接...", "保存", a.submitXtreamConfig)
	})
}

func (a *app) renderAddStalkerForm(w *windowSignals, f *modalFormSignals, inWindow bool) {
	tr := trFunc(w)
	langNow := func(key string) string { return i18n.TForLang(w.appearance.resolvedLang.Peek(), key) }
	urlBad := cfgErrMatches(w, f.cfgError, "请输入有效的 http:// 或 https:// Portal 地址")
	missing := cfgErrMatches(w, f.cfgError, "请填写 Portal 地址和 MAC 地址")
	macBad := cfgErrMatches(w, f.cfgError, "请输入有效的 MAC 地址（如 00:1A:79:00:00:01）")
	urlInvalid := func() bool { return urlBad() || missing() && strings.TrimSpace(f.url.Get()) == "" }
	macInvalid := func() bool { return macBad() || missing() && normalizeStalkerMAC(strings.TrimSpace(f.mac.Get())) == "" }
	onSub := func() {
		if !f.cfgBusy.Get() {
			a.submitStalkerConfig()
		}
	}
	a.renderConfigFormShellWithAlert(w, f, "add-sp-scroll", inWindow, a.cfgBannerExcluding(w, f, urlBad, macBad), func() {
		configFormColumns(func() {
			ui.Field(langNow("Portal 地址 *"), func() {
				lobeInput(f.url, staticStr("http://portal.example.com/c/"), f.cfgBusy.Get, urlInvalid).
					OnChange(func() { a.addSetString(f, f.url, &a.formURL) }).OnSubmit(onSub)
			}).Invalid(urlInvalid).Error(errTextWhen(f.cfgError, urlBad))
			ui.Field(langNow("MAC 地址 *"), func() {
				lobeInput(f.mac, staticStr("00:1A:79:XX:XX:XX"), f.cfgBusy.Get, macInvalid).
					OnChange(func() { a.addSetString(f, f.mac, &a.formMAC) }).OnSubmit(onSub)
			}).Invalid(macInvalid).Error(errTextWhen(f.cfgError, macBad))
			ui.Field(langNow("配置名称"), func() {
				lobeInput(f.title, tr("可选"), f.cfgBusy.Get, staticBool(false)).
					OnChange(func() { a.addSetString(f, f.title, &a.formTitle) })
			})
		}, func() {
			ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
				a.renderConfigDisplaySwitches(w, f, "add-sp", true, false, false, f.cfgBusy.Get)
				ui.Text(tr("Stalker Portal 协议限制：默认关闭实时预览图。")).Style(s.FontSize(11.5), a9DescriptionTextStyle(), s.Padding(0, 4))
			})
		})
		a.renderConfigAdvancedSection(w, f, "add-sp", f.advancedOpen, true, true, f.cfgBusy.Get, false)
	}, func() {
		a.renderAddConfigPrimaryFooter(w, f, "正在握手...", "保存", a.submitStalkerConfig)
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
	a.submitRemoteConfigWithDetection(false)
}

func (a *app) submitRemoteConfigWithDetection(detect bool) {
	defer a.publishUI(changeModal | changeCatalog | changeNotices)
	if a.addConfigSubmitBlocked() {
		return
	}
	if !detect {
		a.setAddLinkProbe(modalLinkProbe{url: strings.TrimSpace(a.formURL)})
	}
	if !a.validateAddConfigEPGURL() || !a.validateAddConfigHeaders() {
		return
	}
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	rawURL := strings.TrimSpace(a.formURL)
	if !m3u.IsValidHTTPURL(rawURL) {
		a.formError = tr("请输入有效的 http:// 或 https:// 订阅地址")
		return
	}
	// APTV Ch. 14.1 duplicateConfig: adding a second config for the same address asks
	// first, and only an explicit 仍然添加 lets the save through. The prompt remembers
	// whether this submit was allowed to sniff, so 仍然添加 replays the same import
	// instead of sniffing the address again (BUG-019).
	urlKey := configRemoteURLKey(rawURL)
	if !a.consumeDuplicateConfigApproval("remote", urlKey) {
		if dup := a.findDuplicateConfig("remote", urlKey, "", ""); dup != nil {
			a.promptDuplicateConfigWithDetect("remote", urlKey, dup.DisplayTitle(), !detect)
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
		a.formError = scrubModalErrorCredentials(clientErr.Error())
		return
	}
	reqCtx := a.addConfigRequestContext()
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
	// Claim the form's submit slot: this supersedes any standalone 检测链接 probe still in
	// flight, and makes this import the only writer of a.addModalBusy until it finishes.
	// finishSubmit hands the slot back on every terminal path, so a later probe is not
	// dropped forever.
	epoch := a.storeEpoch.Load()
	submitSeq := a.beginAddConfigSubmit()
	finishSubmit := func() { a.endAddConfigSubmit(submitSeq) }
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
				a.dispatchUI(changeModal, func() {
					if a.addModalGen != myGen || !a.addModalOpen || !a.addSubmitOwnsForm(submitSeq, epoch) {
						return
					}
					finishSubmit()
					a.addModalBusy = false
					a.applyRemoteLinkOutcome(rawURL, out, failurePrefix)
				})
				return
			}
			a.dispatchUI(changeModal, func() {
				if a.addModalGen != myGen || !a.addModalOpen || !a.addSubmitOwnsForm(submitSeq, epoch) {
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
		a.dispatchUI(changeModal|changeCatalog|changeNotices, func() {
			if a.addModalGen != myGen || !a.addModalOpen || !a.addSubmitOwnsForm(submitSeq, epoch) {
				return
			}
			if fallbackSniffed && a.applySniffedLinkOutcome(rawURL, fallback, failurePrefix) {
				a.addModalBusy = false
				finishSubmit()
				return
			}
			if err != nil {
				a.addModalBusy = false
				finishSubmit()
				a.formError = refreshFailurePrefix + scrubModalErrorCredentials(err.Error())
				return
			}
			a.commitAddModalPreparedConfig(epoch, myGen, submitSeq, prepared, nil, true, "", func(saved *model.Config) string {
				return fmt.Sprintf(tr("已添加订阅「%s」（%d 个频道）"), saved.DisplayTitle(), saved.ChannelCount)
			})
		})
	}()
}

func (a *app) submitXtreamConfig() {
	defer a.publishUI(changeModal | changeCatalog | changeNotices)
	if a.addConfigSubmitBlocked() || !a.validateAddConfigEPGURL() || !a.validateAddConfigHeaders() {
		return
	}
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	serverURL, user, pass := strings.TrimSpace(a.formURL), strings.TrimSpace(a.formUsername), strings.TrimSpace(a.formPassword)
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
	a.submitRefreshedAddConfig(&model.Config{
		Title: title, Type: model.ConfigTypeXtream, RemoteURL: serverURL, Username: user, Password: pass,
	}, tr("Xtream 导入失败："), func(saved *model.Config) string {
		return fmt.Sprintf(tr("已导入 Xtream「%s」（%d 个频道）"), saved.DisplayTitle(), saved.ChannelCount)
	})
}

func (a *app) submitStalkerConfig() {
	defer a.publishUI(changeModal | changeCatalog | changeNotices)
	if a.addConfigSubmitBlocked() || !a.validateAddConfigEPGURL() || !a.validateAddConfigHeaders() {
		return
	}
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	portalURL, mac := strings.TrimSpace(a.formURL), strings.TrimSpace(a.formMAC)
	if portalURL == "" || mac == "" {
		a.formError = tr("请填写 Portal 地址和 MAC 地址")
		return
	}
	if !m3u.IsValidHTTPURL(portalURL) {
		a.formError = tr("请输入有效的 http:// 或 https:// Portal 地址")
		return
	}
	mac = normalizeStalkerMAC(mac)
	if mac == "" {
		a.formError = tr("请输入有效的 MAC 地址（如 00:1A:79:00:00:01）")
		return
	}
	urlKey := configRemoteURLKey(portalURL)
	fingerprint := urlKey + "\x00" + mac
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
	a.submitRefreshedAddConfig(&model.Config{
		Title: title, Type: model.ConfigTypeStalker, RemoteURL: portalURL, Password: mac, NoPreview: true,
	}, tr("Stalker 导入失败："), func(saved *model.Config) string {
		return fmt.Sprintf(tr("已导入 Stalker「%s」（%d 个频道）"), saved.DisplayTitle(), saved.ChannelCount)
	})
}

// editConfigTypeKey keys the Edit Config form's type-dependent subtrees: the
// edited config's type and whether it can refresh.
type editConfigTypeKey struct {
	typ        model.ConfigType
	canRefresh bool
}

func (a *app) renderEditConfigFormBody(w *windowSignals, f *modalFormSignals, inWindow bool) {
	tr := trFunc(w)
	langNow := func(key string) string { return i18n.TForLang(w.appearance.resolvedLang.Peek(), key) }
	if !inWindow {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8), s.Padding(0, 0, 4, 0)).Children(func() {
			ui.Text(tr("修改配置")).Style(s.FontSize(15), s.FontWeight(600), a9HeadingTextStyle(), s.SingleLine(true))
			lobeTag(func() string {
				return editConfigTypeTag(f.cfgType.Get(), w.appearance.resolvedLang.Get())
			}, "", display.TagFilled).Style(s.NoShrink(true))
			ui.Spacer()
		})
	}

	titleBad := cfgErrMatches(w, f.cfgError, "配置名称不能为空")
	urlBad := cfgErrMatches(w, f.cfgError,
		"订阅地址必须为有效的 http:// 或 https:// 地址",
		"服务地址必须为有效的 http:// 或 https:// 地址",
		"Portal 地址必须为有效的 http:// 或 https:// 地址",
	)
	credentialsMissing := cfgErrMatches(w, f.cfgError, "请完整填写服务地址、用户名和密码", "请填写 Portal 地址和 MAC 地址")
	mergeBad := cfgErrMatches(w, f.cfgError, "请至少选择一个有效的来源配置", "部分来源配置已被删除或归档，请重新选择")
	banner := func() string {
		msg := f.cfgError.Get()
		if msg == "" {
			return ""
		}
		if credentialsMissing() || (!titleBad() && !a.cfgErrorShowsAdvanced(w, f) && !urlBad() && !mergeBad()) {
			return msg
		}
		return ""
	}
	empty := func(v string) bool { return strings.TrimSpace(v) == "" }
	editTypeKey := func() editConfigTypeKey {
		return editConfigTypeKey{typ: f.cfgType.Get(), canRefresh: f.cfgCanRefresh.Get()}
	}

	a.renderConfigFormShellWithAlert(w, f, "ecfg-scroll", inWindow, banner, func() {
		ui.Column().Style(s.Width(s.Fill), s.Gap(14)).Disabled(f.cfgBusy).Children(func() {
			configFormColumns(func() {
				input := func(sig *ui.Signal[string], edit *string, invalid func() bool) {
					lobeInput(sig, staticStr(""), staticBool(false), invalid).
						OnChange(func() { a.editSetString(f, sig, edit) }).
						OnSubmit(a.submitEditConfigPrimary)
				}
				ui.Field(langNow("配置名称 *"), func() {
					input(f.title, &a.editCfgTitle, titleBad)
				}).Error(errTextWhen(f.cfgError, titleBad))

				urlInvalid := func() bool { return urlBad() || credentialsMissing() && empty(f.url.Get()) }
				urlNonCredErr := errTextWhen(f.cfgError, func() bool { return urlBad() && !credentialsMissing() })
				ui.Dynamic(func() {
					switch f.cfgType.Get() {
					case model.ConfigTypeRemote:
						ui.Field(langNow("订阅地址 *"), func() {
							input(f.url, &a.editCfgURL, urlInvalid)
						}).Error(errTextWhen(f.cfgError, urlBad))
					case model.ConfigTypeXtream:
						ui.Field(langNow("服务地址 *"), func() {
							input(f.url, &a.editCfgURL, urlInvalid)
						}).Error(urlNonCredErr)
						configFormFieldRow(w, func() {
							ui.Field(langNow("用户名 *"), func() {
								input(f.username, &a.editCfgUsername, func() bool { return credentialsMissing() && empty(f.username.Get()) })
							})
						}, func() {
							ui.Field(langNow("密码 *"), func() {
								lobePasswordInput(f.password, staticStr(""), staticBool(false), func() bool {
									return credentialsMissing() && empty(f.password.Get())
								}).OnChange(func() { a.editSetString(f, f.password, &a.editCfgPassword) }).OnSubmit(a.submitEditConfigPrimary)
							})
						})
					case model.ConfigTypeStalker:
						ui.Field(langNow("Portal 地址 *"), func() {
							input(f.url, &a.editCfgURL, urlInvalid)
						}).Error(urlNonCredErr)
						ui.Field(langNow("MAC 地址 *"), func() {
							input(f.password, &a.editCfgPassword, func() bool { return credentialsMissing() && empty(f.password.Get()) })
						})
					case model.ConfigTypeMerge:
						a.renderMergeSourcePicker(w, f, "ecfg-merge", langNow("聚合成员（按顺序优先）"), errTextWhen(f.cfgError, mergeBad), staticBool(false))
					}
				})
			}, func() {
				ui.Column().Style(s.Width(s.Fill)).Children(func() {
					ui.DynamicOn(editTypeKey, func(key editConfigTypeKey) {
						isStalker := key.typ == model.ConfigTypeStalker
						a.renderConfigDisplaySwitches(w, f, "ecfg", key.canRefresh, !isStalker, !isStalker, staticBool(false))
					})
				})
			})
			ui.DynamicOn(editTypeKey, func(key editConfigTypeKey) {
				isMerge := key.typ == model.ConfigTypeMerge
				a.renderConfigAdvancedSection(w, f, "ecfg", f.advancedOpen, !isMerge, !isMerge, staticBool(false), true)
			})
		})
	}, func() {
		action.Button(tr("取消"), action.ButtonProps{Variant: action.Default}).OnClick(a.closeEditConfigModal)
		ui.Show(f.cfgCanRefresh.Get, func() {
			lobeButton(tr("保存修改"), action.ButtonProps{Variant: action.Default}, f.cfgBusy.Get).
				OnClick(func() { a.saveEditedConfigWithRefresh(false) })
			lobeButton(tr("保存并刷新"), action.ButtonProps{Variant: action.Primary},
				func() bool { return f.cfgRefreshBusy.Get() || f.cfgBusy.Get() }).
				OnClick(a.submitEditConfigPrimary)
		}, func() {
			lobeButton(tr("保存修改"), action.ButtonProps{Variant: action.Primary}, f.cfgBusy.Get).
				OnClick(a.submitEditConfigPrimary)
		})
	})
}

func (a *app) saveEditedConfig() {
	a.saveEditedConfigWithRefresh(false)
}

func (a *app) saveEditedConfigWithRefresh(andRefresh bool) {
	defer a.publishUI(changeModal | changeCatalog | changeNotices)
	// A save that outlived the form it started from must never block the form now on screen
	// (BUG-020). Only the current generation's own save may refuse a second click.
	if a.editConfigSaveOwnedBy(a.addModalGen) {
		return
	}
	if a.editCfgSaving {
		a.clearEditConfigSaving()
	}
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	cur := a.findConfigByID(a.editCfgID)
	if cur == nil {
		a.editCfgError = tr("目标配置不存在或已被删除")
		return
	}
	prevEPGState := captureEPGSourceState(cur)
	title := strings.TrimSpace(a.editCfgTitle)
	if title == "" {
		a.editCfgError = tr("配置名称不能为空")
		return
	}
	epgURL := strings.TrimSpace(a.editCfgEPGURL)
	if epgURL != "" && !m3u.IsValidHTTPURL(epgURL) {
		a.editCfgError = tr("专属 EPG 地址必须为有效的 http:// 或 https:// 地址")
		a.editCfgAdvancedOpen = true
		return
	}
	meta := *cur
	meta.MetaData = maps.Clone(cur.MetaData)
	meta.Title, meta.EPGURL = title, epgURL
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
	if !validCustomHeaderLines(a.editCfgHeaders, true) {
		a.editCfgError = tr("自定义请求头 (每行 Key: Value)")
		a.editCfgAdvancedOpen = true
		return
	}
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
		mac = normalizeStalkerMAC(mac)
		if mac == "" {
			a.editCfgError = tr("请输入有效的 MAC 地址（如 00:1A:79:00:00:01）")
			return
		}
		stalkerConnectionChanged = u != cur.RemoteURL || mac != normalizeStalkerMAC(cur.Password)
		if !stalkerConnectionChanged {
			mac = cur.Password
		}
		if stalkerConnectionChanged {
			delete(meta.MetaData, "endpoint")
			delete(meta.MetaData, "token")
		}
		meta.RemoteURL = u
		meta.Password = mac
	case model.ConfigTypeMerge:
		a.editCfgMergeSelectedIDs = a.pruneMergeSelection(a.editCfgMergeSelectedIDs, cur.ID)
		if len(a.editCfgMergeSelectedIDs) == 0 {
			a.editCfgError = tr("请至少选择一个有效的来源配置")
			return
		}
		meta.MergeSourceIDs = slices.Clone(a.editCfgMergeSelectedIDs)
	}

	mergeMembersChanged := meta.Type == model.ConfigTypeMerge && !slices.Equal(cur.MergeSourceIDs, meta.MergeSourceIDs)
	if mergeMembersChanged {
		a.saveEditedMergeConfig(cur, &meta, andRefresh)
		return
	}

	if stalkerConnectionChanged {
		// A portal/MAC change rewrites every channel of the playlist and commits it with a CAS
		// loop: run that off the UI thread whenever a dispatcher can bring the result back.
		if a.runsModalWritesAsync() {
			a.saveEditedStalkerConnectionAsync(cur, &meta, andRefresh)
			return
		}
		if err := a.saveEditedStalkerConnection(cur, &meta); err != nil {
			if errors.Is(err, store.ErrConfigConflict) {
				a.reloadAfterEditConfigConflict()
				return
			}
			a.editCfgError = err.Error()
			return
		}
	} else if a.store != nil {
		finish, err := a.beginUIStoreBarrier("")
		if err != nil {
			if err.Error() == a.locText("应用正在退出") {
				a.editCfgError = tr("应用正在退出")
			} else {
				a.editCfgError = tr("保存失败：") + err.Error()
			}
			return
		}
		defer finish()
		if a.testBeforeStoreWrite != nil {
			a.testBeforeStoreWrite()
		}
		var newRev int64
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
	a.updateAutoRefreshAvailability()
	a.reloadEditedConfigEPG(cur, prevEPGState)
	a.closeEditConfigModal()
	prefix := tr("已更新配置「")
	a.setNotice(prefix+cur.DisplayTitle()+playerClosingQuote(prefix), false)
	a.publishUI(changeModal | changeCatalog | changeNotices)
	if andRefresh && isConfigRefreshable(cur) {
		a.refreshConfigInScopeAsync(cur, configLoadForTarget)
	}
}

type epgSourceState struct {
	epgURL, remoteURL, username, password, proxyID string
	urlTvgs, mergeIDs                              []string
	headers                                        map[string]string
	directProxy                                    bool
}

func captureEPGSourceState(cfg *model.Config) epgSourceState {
	if cfg == nil {
		return epgSourceState{}
	}
	return epgSourceState{
		epgURL: cfg.EPGURL, urlTvgs: slices.Clone(cfg.URLTvgs), headers: maps.Clone(cfg.Headers),
		remoteURL: cfg.RemoteURL, username: cfg.Username, password: cfg.Password,
		proxyID: cfg.ProxyID, directProxy: cfg.DirectProxy(), mergeIDs: slices.Clone(cfg.MergeSourceIDs),
	}
}

func (s epgSourceState) sameAs(o epgSourceState) bool {
	return s.epgURL == o.epgURL && s.remoteURL == o.remoteURL && s.username == o.username &&
		s.password == o.password && s.proxyID == o.proxyID && s.directProxy == o.directProxy &&
		slices.Equal(s.urlTvgs, o.urlTvgs) && maps.Equal(s.headers, o.headers) && slices.Equal(s.mergeIDs, o.mergeIDs)
}

func (a *app) reloadEditedConfigEPG(cfg *model.Config, prev epgSourceState) {
	if cfg == nil || captureEPGSourceState(cfg).sameAs(prev) {
		return
	}
	if cfg.ID == a.player.configID {
		a.reloadLiveSettingsEPG()
		return
	}
	if playing := a.findConfigByID(a.player.configID); playing != nil &&
		playing.Type == model.ConfigTypeMerge && slices.Contains(playing.MergeSourceIDs, cfg.ID) {
		a.reloadLiveSettingsEPG()
	}
}

func (a *app) saveEditedMergeConfig(cur, meta *model.Config, andRefresh bool) {
	st := a.store
	epoch := a.storeEpoch.Load()
	id, expectedRev, formGen := cur.ID, cur.Rev, a.addModalGen
	origin, hasOrigin := a.editConfigOrigin()
	lang := a.settings.language
	tr := func(key string) string { return i18n.T(lang, key) }
	ctx := a.baseContext()
	beforeWrite := a.testBeforeStoreWrite
	rebuilt := shallowCloneConfig(cur)
	members := make([]*model.Config, 0, len(meta.MergeSourceIDs))
	if st == nil {
		for _, memberID := range meta.MergeSourceIDs {
			members = append(members, shallowCloneConfig(a.findConfigByID(memberID)))
		}
	}
	if !a.beginStoreWrite() {
		return
	}
	// Bind the in-flight state to this form generation (BUG-020): a save still writing when
	// the user closes the modal and opens another config must release only its own slot, and
	// a second save of this same merge row is refused while one is in flight.
	if !a.beginEditConfigSave(id) {
		a.endStoreWrite()
		return
	}
	a.editCfgError = ""
	rebuildAndSave := func() error {
		defer a.endStoreWrite()
		a.storeRestoreMu.RLock()
		defer a.storeRestoreMu.RUnlock()
		if a.storeEpoch.Load() != epoch || a.storeRestorePending.Load() {
			return store.ErrConfigConflict
		}
		var expectedDeps map[string]store.ExpectedDepState
		if st != nil {
			fresh, err := st.GetConfig(id)
			if errors.Is(err, sql.ErrNoRows) {
				return store.ErrConfigConflict
			}
			if err != nil {
				return err
			}
			if fresh.Rev != expectedRev || (hasOrigin && !configMetadataMatchesEditBaseline(fresh, &origin, meta)) {
				return store.ErrConfigConflict
			}
			rebuilt = fresh
			expectedDeps = make(map[string]store.ExpectedDepState, len(meta.MergeSourceIDs))
			for _, memberID := range meta.MergeSourceIDs {
				member, err := st.GetConfig(memberID)
				if errors.Is(err, sql.ErrNoRows) || (err == nil && (member.Type == model.ConfigTypeMerge || (member.Archive && !slices.Contains(fresh.MergeSourceIDs, memberID)))) {
					return store.ErrConfigConflict
				}
				if err != nil {
					return err
				}
				member.NormalizeDefaults()
				members = append(members, member)
				expectedDeps[memberID] = store.ExpectedDepState{Exists: true, Archive: member.Archive, Rev: member.Rev}
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		applyConfigMetadata(rebuilt, meta, expectedRev)
		if err := source.RefreshConfig(ctx, nil, rebuilt, members); err != nil {
			return fmt.Errorf("%s%w", tr("重新聚合失败："), err)
		}
		if st == nil {
			return nil
		}
		prep, err := store.PrepareConfigSaveNormalized(rebuilt)
		if err != nil {
			return err
		}
		if beforeWrite != nil {
			beforeWrite()
		}
		rebuilt.Rev, err = st.SavePreparedConfigCASWithDeps(prep, expectedRev, expectedDeps)
		return err
	}
	run := func() {
		err := rebuildAndSave()
		a.dispatchUI(changeModal|changeCatalog|changeNotices, func() {
			// Only the sequence that started this save may release it: a reopen has already
			// dropped the stale slot, and a newer save on the reopened form owns its own.
			a.releaseEditConfigSave(formGen, id)
			if a.storeEpoch.Load() != epoch {
				return
			}
			formCurrent := a.editCfgModalOpen && a.editCfgID == id && a.addModalGen == formGen
			if err != nil {
				if formCurrent {
					if errors.Is(err, store.ErrConfigConflict) {
						a.reloadAfterEditConfigConflict()
					} else {
						a.editCfgError = tr("保存失败：") + err.Error()
					}
				}
				return
			}
			for _, member := range members {
				if current := a.findConfigByID(member.ID); current != nil && current.Rev < member.Rev {
					member.Selected, member.Seq = current.Selected, current.Seq
					*current = *member
					a.markConfigChannelsLoaded(current.ID)
					a.bumpConfigRev(current.ID)
				}
			}
			current := a.findConfigByID(id)
			if current == nil {
				return
			}
			if current.Rev <= rebuilt.Rev {
				prevEPGState := captureEPGSourceState(current)
				rebuilt.Selected, rebuilt.Seq = current.Selected, current.Seq
				*current = *rebuilt
				a.markConfigChannelsLoaded(current.ID)
				a.bumpConfigRev(current.ID)
				a.reloadEditedConfigEPG(current, prevEPGState)
			}
			if formCurrent {
				a.closeEditConfigModal()
			}
			a.updateAutoRefreshAvailability()
			prefix := tr("已更新聚合配置「")
			a.setNotice(prefix+current.DisplayTitle()+playerClosingQuote(prefix), false)

			if formCurrent && andRefresh {
				a.refreshConfigInScopeAsync(current, configLoadForTarget)
			}
		})
	}
	if a.hasDispatcher() {
		go run()
	} else {
		run()
	}
}

func (a *app) reloadAfterEditConfigConflict() {
	a.editCfgError = i18n.T(a.settings.language, "配置已被其他操作修改，已重新载入最新内容，请确认后重试")
	a.reloadFromStore()
	if fresh := a.findConfigByID(a.editCfgID); fresh != nil {
		a.loadEditConfigFields(fresh)
		a.setEditConfigOrigin(fresh)
	}
	a.publishUI(changeModal | changeCatalog)
}

// configMetadataMatchesEditBaseline reports whether stored still holds either origin or write metadata.
func configMetadataMatchesEditBaseline(stored, origin, write *model.Config) bool {
	if stored == nil || origin == nil || write == nil {
		return false
	}
	eq := func(s, o, w string) bool { return s == o || s == w }
	if !eq(stored.DisplayTitle(), origin.DisplayTitle(), write.DisplayTitle()) ||
		!eq(stored.RemoteURL, origin.RemoteURL, write.RemoteURL) ||
		!eq(stored.Username, origin.Username, write.Username) ||
		!eq(stored.Password, origin.Password, write.Password) ||
		!eq(stored.EPGURL, origin.EPGURL, write.EPGURL) ||
		!eq(strings.TrimSpace(stored.ProxyID), strings.TrimSpace(origin.ProxyID), strings.TrimSpace(write.ProxyID)) {
		return false
	}
	if (stored.RefreshInterval != origin.RefreshInterval && stored.RefreshInterval != write.RefreshInterval) ||
		(stored.AutoRefresh != origin.AutoRefresh && stored.AutoRefresh != write.AutoRefresh) ||
		(stored.AutoRefreshPreview != origin.AutoRefreshPreview && stored.AutoRefreshPreview != write.AutoRefreshPreview) ||
		(stored.NoPreview != origin.NoPreview && stored.NoPreview != write.NoPreview) ||
		(stored.HideDelay != origin.HideDelay && stored.HideDelay != write.HideDelay) ||
		(!maps.Equal(stored.Headers, origin.Headers) && !maps.Equal(stored.Headers, write.Headers)) {
		return false
	}
	storedMeta := configMetadataWithoutStalkerSession(stored.MetaData)
	return (maps.Equal(storedMeta, configMetadataWithoutStalkerSession(origin.MetaData)) ||
		maps.Equal(storedMeta, configMetadataWithoutStalkerSession(write.MetaData))) &&
		(slices.Equal(stored.MergeSourceIDs, origin.MergeSourceIDs) || slices.Equal(stored.MergeSourceIDs, write.MergeSourceIDs))
}

func configMetadataWithoutStalkerSession(meta map[string]string) map[string]string {
	out := make(map[string]string, len(meta))
	for k, v := range meta {
		if k != "endpoint" && k != "token" {
			out[k] = v
		}
	}
	return out
}

type stalkerConnectionEdit struct {
	id        string
	selected  bool
	origin    model.Config
	hasOrigin bool
	meta      *model.Config
}

func rewriteStalkerConfigChannels(base, meta *model.Config) *model.Config {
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
	return cp
}

func runStalkerConnectionWrite(st *store.Store, lang string, edit stalkerConnectionEdit) (*model.Config, error) {
	tr := func(key string) string { return i18n.T(lang, key) }
	loadBase := func() (*model.Config, error) {
		fresh, err := st.GetConfig(edit.id)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, store.ErrConfigConflict
			}
			return nil, fmt.Errorf("%s：%w", tr("读取配置失败"), err)
		}
		fresh.NormalizeDefaults()
		fresh.Selected = edit.selected
		return fresh, nil
	}
	base, err := loadBase()
	if err != nil {
		return nil, err
	}
	for attempt := range 4 {
		if attempt > 0 {
			if base, err = loadBase(); err != nil {
				return nil, err
			}
		}
		if edit.hasOrigin && !configMetadataMatchesEditBaseline(base, &edit.origin, edit.meta) {
			return nil, store.ErrConfigConflict
		}
		cp := rewriteStalkerConfigChannels(base, edit.meta)
		prep, prepErr := store.PrepareConfigSaveNormalized(cp)
		if prepErr != nil {
			return nil, prepErr
		}
		newRev, saveErr := st.SavePreparedConfigCAS(prep, base.Rev)
		if saveErr != nil {
			if errors.Is(saveErr, store.ErrConfigConflict) {
				continue
			}
			return nil, saveErr
		}
		cp.Selected = edit.selected
		cp.Rev = newRev
		return cp, nil
	}
	return nil, store.ErrConfigConflict
}

func (a *app) saveEditedStalkerConnection(cur, meta *model.Config) error {
	if a.store == nil {
		cp := rewriteStalkerConfigChannels(cur, meta)
		cp.Selected = cur.Selected
		*cur = *cp
		a.markConfigChannelsLoaded(cur.ID)
		return nil
	}
	origin, hasOrigin := a.editConfigOrigin()
	edit := stalkerConnectionEdit{id: cur.ID, selected: cur.Selected, origin: origin, hasOrigin: hasOrigin, meta: meta}
	finish, err := a.beginUIStoreWrite("保存失败：")
	if err != nil {
		return err
	}
	defer finish()
	written, err := runStalkerConnectionWrite(a.store, a.settings.language, edit)
	if err != nil {
		return fmt.Errorf("%s%w", a.locText("保存失败："), err)
	}
	if written == nil {
		return fmt.Errorf("%s%w", a.locText("保存失败："), store.ErrConfigConflict)
	}
	*cur = *written
	a.markConfigChannelsLoaded(cur.ID)
	return nil
}

func (a *app) saveEditedStalkerConnectionAsync(cur, meta *model.Config, andRefresh bool) {
	id, formGen := cur.ID, a.addModalGen
	origin, hasOrigin := a.editConfigOrigin()
	edit := stalkerConnectionEdit{id: id, selected: cur.Selected, origin: origin, hasOrigin: hasOrigin, meta: meta}
	var written *model.Config
	a.runGuardedModalWrite(modalWriteEditConfig, id, formGen, &a.editCfgError, false,
		func() bool { return a.editCfgModalOpen && a.editCfgID == id && a.addModalGen == formGen },
		func(st *store.Store, lang string) (err error) {
			written, err = runStalkerConnectionWrite(st, lang, edit)
			return err
		},
		func(lang string, formCurrent bool, err error) {
			tr := func(key string) string { return i18n.T(lang, key) }
			if err != nil {
				if !formCurrent {
					return
				}
				if errors.Is(err, store.ErrConfigConflict) {
					a.reloadAfterEditConfigConflict()
					return
				}
				a.editCfgError = tr("保存失败：") + err.Error()
				return
			}
			live := a.findConfigByID(id)
			if live == nil {
				return
			}
			if written == nil {
				if formCurrent {
					a.reloadAfterEditConfigConflict()
				}
				return
			}
			if live.Rev < written.Rev {
				prevEPGState := captureEPGSourceState(live)
				written.Selected, written.Seq = live.Selected, live.Seq
				*live = *written
				a.markConfigChannelsLoaded(id)
				a.bumpConfigRev(id)
				a.reloadEditedConfigEPG(live, prevEPGState)
			}
			if formCurrent {
				a.closeEditConfigModal()
			}
			a.updateAutoRefreshAvailability()
			prefix := tr("已更新配置「")
			a.setNotice(prefix+live.DisplayTitle()+playerClosingQuote(prefix), false)
			if formCurrent && andRefresh && isConfigRefreshable(live) {
				a.refreshConfigInScopeAsync(live, configLoadForTarget)
			}
		})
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

func renderChannelModalTitle(title string) {
	ui.Text(title).Style(s.FontSize(16), s.FontWeight(600), a9HeadingTextStyle(), s.SingleLine(true), s.NoShrink(true))
	layout.Divider(layout.DividerProps{})
}

func renderChannelModalFooter(actions func()) {
	layout.Divider(layout.DividerProps{})
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Justify(s.End), s.Gap(8), s.NoShrink(true)).Children(actions)
}

func (a *app) renderChannelSharedExtraFields(
	w *windowSignals, f *modalFormSignals, langNow func(string) string, tr func(string) func() string,
	submit func(), editMode bool, tvgShiftBad func() bool, logoRev *uint64, renderLogoImport func(),
) {
	optPh := tr("可选")
	tvgPh := optPh
	logoPh := tr("https://...（可选）")
	proxyPh := tr("host:port（可选）")
	catchupSrcLabel := langNow("回看地址模板 (catchup-source)")
	busy := func() bool { return f.chBusy.Get() }
	if editMode {
		tvgPh = staticStr("")
		logoPh = staticStr("")
		proxyPh = optPh
		catchupSrcLabel = langNow("回看模板 (catchup-source)")
	}
	configFormFieldRow(w, func() {
		ui.Field("EPG ID (tvg-id)", func() {
			a.channelFormInput(f, f.chTvgID, &a.chFormTvgID, &a.editChTvgID, tvgPh, staticBool(false), submit)
		})
	}, func() {
		ui.Field(langNow("EPG 名称 (tvg-name)"), func() {
			a.channelFormInput(f, f.chTvgName, &a.chFormTvgName, &a.editChTvgName, tvgPh, staticBool(false), submit)
		})
	})
	if editMode && tvgShiftBad != nil {
		ui.Field(langNow("EPG 时区偏移 (tvg-shift)"), func() {
			a.channelFormInput(f, f.chTvgShift, nil, &a.editChTvgShift,
				func() string { return i18n.IsolateDisplayLTR(w.appearance.resolvedLang.Peek(), "+8 / -1 / 0.5") }, tvgShiftBad, submit)
		}).Error(errTextWhen(f.chError, tvgShiftBad))
	}
	ui.Field(langNow("台标链接 (tvg-logo)"), func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Column().Style(s.Grow(1), s.MinWidth(s.Px(0))).Children(func() {
				a.channelLogoFormInput(f, f.chLogo, &a.chFormLogo, &a.editChLogo, logoRev, logoPh, submit)
			})
			renderLogoImport()
		})
	})
	configFormFieldRow(w, func() {
		ui.Field("User-Agent", func() {
			a.channelFormInput(f, f.chUA, &a.chFormUA, &a.editChUA, optPh, staticBool(false), submit)
		})
	}, func() {
		ui.Field("Referer", func() {
			a.channelFormInput(f, f.chReferer, &a.chFormReferer, &a.editChReferer, optPh, staticBool(false), submit)
		})
	})
	ui.Field(langNow("自定义请求头 (每行 Key: Value)"), func() {
		lobeTextArea(f.chHeaders, tr("每行一条 Key: Value"), 2, 4, busy, staticBool(false)).
			OnChange(func() { a.chSetString(f, f.chHeaders, &a.chFormHeaders, &a.editChHeaders) })
	})
	configFormFieldRow(w, func() {
		ui.Field(langNow("回看模式 (catchup)"), func() {
			lobeSelectOptions(f.chCatchup, func() []field.SelectOption {
				return catchupModeSelectOptions(string(w.appearance.resolvedLang.Peek()), f.chCatchup.Peek())
			}, 0, busy, func(string) { a.chSetString(f, f.chCatchup, &a.chFormCatchup, &a.editChCatchup) })
		})
	}, func() {
		ui.Field(catchupSrcLabel, func() {
			a.channelFormInput(f, f.chCatchupSource, &a.chFormCatchupSource, &a.editChCatchupSource, optPh, staticBool(false), submit)
		})
	})
	configFormFieldRow(w, func() {
		ui.Field(langNow("HTTP 代理"), func() {
			a.channelFormInput(f, f.chHTTPProxy, &a.chFormHTTPProxy, &a.editChHTTPProxy, proxyPh, staticBool(false), submit)
		})
	}, func() {
		ui.Field(langNow("SOCKS5 代理"), func() {
			a.channelFormInput(f, f.chSOCKS5Proxy, &a.chFormSOCKS5Proxy, &a.editChSOCKS5Proxy, proxyPh, staticBool(false), submit)
		})
	})
}

// channelFormInput binds one shared channel-form text field to the add or edit draft.
func (a *app) channelFormInput(f *modalFormSignals, sig *ui.Signal[string], add, edit *string, placeholder func() string, invalid func() bool, submit func()) *ui.TextInputElement {
	busy := func() bool { return f.chBusy.Get() }
	return lobeInput(sig, placeholder, busy, invalid).
		OnChange(func() { a.chSetString(f, sig, add, edit) }).
		OnSubmit(submit)
}

func (a *app) channelAddFormInput(f *modalFormSignals, sig *ui.Signal[string], add *string, placeholder func() string, invalid func() bool, submit func()) *ui.TextInputElement {
	busy := func() bool { return f.chBusy.Get() }
	return lobeInput(sig, placeholder, busy, invalid).
		OnChange(func() { a.chAddSetString(f, sig, add) }).
		OnSubmit(submit)
}

func (a *app) channelLogoFormInput(f *modalFormSignals, sig *ui.Signal[string], add, edit *string, rev *uint64, placeholder func() string, submit func()) *ui.TextInputElement {
	busy := func() bool { return f.chBusy.Get() }
	return lobeInput(sig, placeholder, busy, staticBool(false)).
		OnChange(func() {
			a.chSetString(f, sig, add, edit)
			if rev != nil {
				*rev++
			}
		}).
		OnSubmit(submit)
}

func (a *app) mountAddChannelModal(w *windowSignals, f *modalFormSignals) {
	tr := trFunc(w)
	lobeModalKeyed("modal-add-ch", w.modal.addChannelOpen, func() {
		if f.chBusy.Peek() {
			w.modal.addChannelOpen.Set(true)
			return
		}
		a.closeAddChannelModal()
	}, func() {
		ui.Shortcut(ui.Cmd, ui.KeyEnter, a.submitChannelModalForm)
		ui.DynamicOn(func() string { return string(w.appearance.resolvedLang.Get()) }, func(string) {
			langNow := func(key string) string { return i18n.TForLang(w.appearance.resolvedLang.Peek(), key) }
			urlBad := cfgErrMatches(w, f.chError, "请输入有效的直播流地址（http/https/rtsp/rtmp/rtp 等）")
			fusionBad := cfgErrMatches(w, f.chError, "请填写有效的视频流地址与音频流地址")
			alertShows := func() bool {
				if f.chError.Get() == "" || f.chTab.Get() == 1 {
					return false
				}
				if f.chTab.Get() == 0 {
					return !urlBad()
				}
				if f.chTab.Get() == 2 {
					return !fusionBad()
				}
				return true
			}
			maxBody := a9BodyMaxHeight(w, 310, 210, 150, alertShows)
			submit := a.submitChannelModalForm

			ui.Column().Style(a9ClampedWidth(w, 520, 320, 48), s.Gap(12)).Children(func() {
				renderChannelModalTitle(langNow("添加频道"))

				action.Segmented(f.chTab, []string{
					langNow("单个频道"), langNow("多个频道"), langNow("融合频道"), langNow("从收藏添加"),
				}, action.SegmentedProps{
					Variant: action.SegmentedFilled,
					Size:    theme.Small,
					Block:   true,
				}).Disabled(f.chBusy)
				chTabWatchFirst := true
				ui.Watch(f.chTab.Get, func(cur, prev int) {
					if chTabWatchFirst {
						chTabWatchFirst = false
						return
					}
					if cur == prev {
						return
					}
					if f.chBusy.Get() {
						f.chTab.Set(prev)
						return
					}
					a.channelModalTab = cur
					if a.channelFormError != "" {
						a.channelFormError = ""
						a.publishUI(changeModal)
					}
				})

				ui.Dynamic(func() {
					switch f.chTab.Get() {
					case 0:
						ui.Show(func() bool { return f.chError.Get() != "" && !urlBad() }, func() {
							feedback.Alert(f.chError, feedback.AlertProps{Type: feedback.Error})
						})
						layout.ScrollArea(layout.ScrollAreaProps{}, func() {
							ui.Column().Style(s.Width(s.Fill), s.Gap(10), s.Padding(2, 14, 6, 2)).Children(func() {
								ui.Field(langNow("频道链接 *"), func() {
									a.channelFormInput(f, f.chURL, &a.chFormURL, &a.editChURL, tr("http:// / rtsp:// / rtmp:// / rtp://"), urlBad, submit)
								}).Error(errTextWhen(f.chError, urlBad))
								configFormFieldRow(w, func() {
									ui.Field(langNow("频道名称"), func() {
										a.channelFormInput(f, f.chName, &a.chFormName, &a.editChName, tr("例如：CCTV-1"), staticBool(false), submit)
									})
								}, func() {
									ui.Field(langNow("分组名称"), func() {
										a.channelFormInput(f, f.chGroup, &a.chFormGroup, &a.editChGroup, tr("留空归入「未分类」"), staticBool(false), submit)
									})
								})
								a.renderChannelSharedExtraFields(w, f, langNow, tr, submit, false, nil, &a.chFormLogoRev, func() {
									a.renderChannelLogoImportButton(w)
								})
							})
						}).Style(s.Width(s.Fill), maxBody)

					case 1:
						layout.ScrollArea(layout.ScrollAreaProps{}, func() {
							ui.Column().Style(s.Width(s.Fill), s.Padding(2, 14, 6, 2)).Children(func() {
								ui.Field(langNow("M3U / TXT 频道内容"), func() {
									lobeTextArea(f.chBatchText, staticStr("CCTV-1,http://...\nCCTV-2,http://..."), 8, 12,
										func() bool { return f.chBusy.Get() }, func() bool { return f.chError.Get() != "" }).
										OnChange(func() { a.chAddSetString(f, f.chBatchText, &a.chFormBatchText) })
								}).Error(f.chError)
							})
						}).Style(s.Width(s.Fill), maxBody)

					case 2:
						ui.Show(func() bool { return f.chError.Get() != "" && !fusionBad() }, func() {
							feedback.Alert(f.chError, feedback.AlertProps{Type: feedback.Error})
						})
						videoBad := func() bool {
							return fusionBad() && !m3u.IsSupportedStreamURL(strings.TrimSpace(f.chFusVideo.Get()))
						}
						audioBad := func() bool {
							return fusionBad() && !m3u.IsSupportedStreamURL(strings.TrimSpace(f.chFusAudio.Get()))
						}
						layout.ScrollArea(layout.ScrollAreaProps{}, func() {
							ui.Column().Style(s.Width(s.Fill), s.Gap(10), s.Padding(2, 14, 6, 2)).Children(func() {
								configFormFieldRow(w, func() {
									ui.Field(langNow("频道名称 *"), func() {
										a.channelAddFormInput(f, f.chName, &a.chFormName, tr("例如：CCTV-1 融合流"), staticBool(false), submit)
									})
								}, func() {
									ui.Field(langNow("分组名称"), func() {
										a.channelAddFormInput(f, f.chGroup, &a.chFormGroup, tr("留空归入「未分类」"), staticBool(false), submit)
									})
								})
								ui.Field(langNow("视频流地址 *"), func() {
									a.channelAddFormInput(f, f.chFusVideo, &a.chFusionVideoURL, tr("http://...（高画质视频源）"), videoBad, submit)
								}).Error(errTextWhen(f.chError, videoBad))
								ui.Field(langNow("音频流地址 *"), func() {
									a.channelAddFormInput(f, f.chFusAudio, &a.chFusionAudioURL, tr("http://...（独立音轨源）"), audioBad, submit)
								}).Error(errTextWhen(f.chError, func() bool { return audioBad() && !videoBad() }))
								configFormFieldRow(w, func() {
									ui.Field(langNow("视频偏移（ms）"), func() {
										lobeNumberInput(f.fusVDelay, -5000, 5000, 50, func() bool { return f.chBusy.Get() },
											func(float64) {
												a.chAddSetFloat(f, f.fusVDelay, &a.chFusionVideoDelay)
											})
									})
								}, func() {
									ui.Field(langNow("音频偏移（ms）"), func() {
										lobeNumberInput(f.fusADelay, -5000, 5000, 50, func() bool { return f.chBusy.Get() },
											func(float64) {
												a.chAddSetFloat(f, f.fusADelay, &a.chFusionAudioDelay)
											})
									})
								})
							})
						}).Style(s.Width(s.Fill), maxBody)

					case 3:
						ui.Show(func() bool { return f.chError.Get() != "" }, func() {
							feedback.Alert(f.chError, feedback.AlertProps{Type: feedback.Error})
						})
						layout.Block(layout.BlockProps{Variant: layout.BlockOutlined}).
							Style(s.Width(s.Fill), a9RadiusStyle(), s.Overflow(s.Clip)).
							Children(func() {
								layout.ScrollArea(layout.ScrollAreaProps{}, func() {
									ui.Column().Style(s.Width(s.Fill), s.Padding(6, 12), s.Gap(4)).Children(func() {
										ui.Show(func() bool { return len(f.favorites.Get()) == 0 }, func() {
											ui.Column().Style(s.Width(s.Fill), s.Padding(24, 8), s.Align(s.Center), s.Justify(s.Center)).Children(func() {
												ui.Text(tr("暂无收藏频道，请先在频道列表中收藏频道")).Style(s.FontSize(13), a9DescriptionTextStyle())
											})
										})
										ui.For(f.favorites, func(fav model.Favorite) string { return fav.Key }, func(fav model.Favorite) {
											favCh := fav.Channel
											rowKey := "add-fav-row-" + fav.Key
											btnKey := "add-fav-btn-" + fav.Key
											ui.Row().Key(rowKey).Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8), s.Padding(5, 0)).Children(func() {
												ui.Column().Style(s.Grow(1), s.MinWidth(s.Px(0)), s.Gap(2)).Children(func() {
													ui.Text(favCh.Name()).Style(s.FontSize(13), s.FontWeight(500), a9PrimaryTextStyle(), s.SingleLine(true))
													sub := favCh.Group()
													if u := redactDisplayURL(favCh.URL()); u != "" {
														sub = sub + " · " + u
													}
													ui.Text(sub).Style(s.FontSize(11), a9DescriptionTextStyle(), s.SingleLine(true))
												})
												ui.Show(func() bool { return f.favAdded.Has(fav.Key) }, func() {
													lobeTag(tr("完成"), "", display.TagFilled).Style(s.NoShrink(true))
												}, func() {
													lobeButton(tr("添加"), action.ButtonProps{Variant: action.Primary, Size: theme.Small}, f.chBusy.Get).
														Key(btnKey).
														OnClick(func() {
															a.submitFavoriteChannelWithCompletion(favCh, func() {
																f.favAdded.Add(fav.Key)
															})
														})
												})
											})
										})
									})
								}).Style(s.Width(s.Fill), maxBody)
							})
					}
				})

				renderChannelModalFooter(func() {
					closeLabel := func() string {
						if f.chTab.Get() == 3 {
							return i18n.TForLang(w.appearance.resolvedLang.Get(), "关闭")
						}
						return i18n.TForLang(w.appearance.resolvedLang.Get(), "取消")
					}
					lobeButton(closeLabel, action.ButtonProps{Variant: action.Default}, f.chBusy.Get).OnClick(a.closeAddChannelModal)
					ui.Dynamic(func() {
						var key string
						var label func() string
						switch f.chTab.Get() {
						case 0:
							key, label = "submit-single-ch", tr("保存频道")
						case 1:
							key, label = "submit-batch-ch", func() string {
								if f.chBusy.Get() {
									return i18n.TForLang(w.appearance.resolvedLang.Get(), "正在解析...")
								}
								return i18n.TForLang(w.appearance.resolvedLang.Get(), "批量添加")
							}
						case 2:
							key, label = "submit-fusion-ch", tr("保存融合频道")
						}
						if key == "" {
							return
						}
						lobeButton(label, action.ButtonProps{Variant: action.Primary}, f.chBusy.Get).Key(key).OnClick(submit)
					})
				})
			})
		})
	})
}

// renderAddChannelModal mounts the Add Channel sheet for a standalone view.
func (a *app) renderAddChannelModal() {
	a.standaloneModalWindow(func(w *windowSignals, f *modalFormSignals) {
		a.mountAddChannelModal(w, f)
	})
}

func (a *app) writableChannelModalConfig() (*model.Config, bool) {
	if a.addChannelModalWriteInFlight() {
		return nil, false
	}
	cur := a.findConfigByID(a.channelModalCfgID)
	if cur == nil {
		a.channelFormError = i18n.T(a.settings.language, "目标配置不存在")
		return nil, false
	}
	if !isConfigWritable(cur) {
		a.channelFormError = i18n.T(a.settings.language, "仅本地配置和空白配置支持手动添加频道")
		return nil, false
	}
	return cur, true
}

func (a *app) submitSingleChannel() {
	defer a.publishUI(changeModal | changeCatalog | changeNotices)
	cur, ok := a.writableChannelModalConfig()
	if !ok {
		return
	}
	rawURL := strings.TrimSpace(a.chFormURL)
	if !m3u.IsSupportedStreamURL(rawURL) {
		a.channelFormError = i18n.T(a.settings.language, "请输入有效的直播流地址（http/https/rtsp/rtmp/rtp 等）")
		return
	}
	if msg := a.validateChannelFormExtras(a.chFormHeaders, a.chFormHTTPProxy, a.chFormSOCKS5Proxy); msg != "" {
		a.channelFormError = msg
		return
	}
	group, groupErr := a.validateChannelFormGroup(a.chFormGroup)
	if groupErr != "" {
		a.channelFormError = groupErr
		return
	}
	ch := model.Channel{
		model.KeyURL: rawURL, model.KeyName: strings.TrimSpace(a.chFormName), model.KeyGroupTitle: group,
		model.KeyTvgID: strings.TrimSpace(a.chFormTvgID), model.KeyTvgName: strings.TrimSpace(a.chFormTvgName), model.KeyTvgLogo: strings.TrimSpace(a.chFormLogo),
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
	a.submitConstructedChannel(cur, ch)
}

func (a *app) submitConstructedChannel(cur *model.Config, ch model.Channel) {
	if a.runsModalWritesAsync() {
		a.commitAddedChannelToConfigAsync(cur, ch, nil)
		return
	}
	if a.commitAddedChannelToConfig(cur, ch) {
		a.closeAddChannelModal()
	}
}

func (a *app) submitFavoriteChannelWithCompletion(favCh model.Channel, onAdded func()) bool {
	defer a.publishUI(changeModal | changeCatalog | changeNotices)
	cur, ok := a.writableChannelModalConfig()
	if !ok {
		return false
	}
	if favCh == nil {
		a.channelFormError = i18n.T(a.settings.language, "目标收藏频道无效")
		return false
	}
	cloned := favCh.Clone()
	delete(cloned, model.KeyEntryID)
	a.channelFormError = ""
	if a.runsModalWritesAsync() {
		return a.commitAddedChannelToConfigAsync(cur, cloned, onAdded)
	}
	if !a.commitAddedChannelToConfig(cur, cloned) {
		return false
	}
	onAdded()
	return true
}

func (a *app) submitFusionChannel() {
	defer a.publishUI(changeModal | changeCatalog | changeNotices)
	cur, ok := a.writableChannelModalConfig()
	if !ok {
		return
	}
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	vid, aud := strings.TrimSpace(a.chFusionVideoURL), strings.TrimSpace(a.chFusionAudioURL)
	if !m3u.IsSupportedStreamURL(vid) || !m3u.IsSupportedStreamURL(aud) {
		a.channelFormError = tr("请填写有效的视频流地址与音频流地址")
		return
	}
	name := strings.TrimSpace(a.chFormName)
	if name == "" {
		name = tr("融合频道")
	}
	group, groupErr := a.validateChannelFormGroup(a.chFormGroup)
	if groupErr != "" {
		a.channelFormError = groupErr
		return
	}
	a.submitConstructedChannel(cur, model.Channel{
		model.KeyURL: vid, model.KeyName: name, model.KeyGroupTitle: group, model.KeyIsFusion: "1",
		model.KeyFusionVideo: vid, model.KeyFusionAudio: aud,
		model.KeyVideoDelay: strconv.Itoa(int(a.chFusionVideoDelay)),
		model.KeyAudioDelay: strconv.Itoa(int(a.chFusionAudioDelay)),
	})
}

func (a *app) captureAddChannelWrite(cur *model.Config, ch model.Channel) addChannelWrite {
	tr := func(key string) string { return i18n.T(a.settings.language, key) }
	return addChannelWrite{
		cfgID: cur.ID, formGen: a.channelModalGen, channel: ch.Clone(), selected: cur.Selected,
		readFailed: tr("读取配置失败，请重试"), targetMissing: tr("目标配置不存在或已被删除"),
		notWritable: tr("仅本地配置和空白配置支持手动添加频道"), saveFailed: tr("保存失败："),
		busyRetry: tr("目标配置正在被其他操作修改，请重试"),
	}
}

func runAddChannelCAS(st *store.Store, cur *model.Config, w addChannelWrite) (next, observed *model.Config, err error) {
	for attempt := 0; attempt < 4; attempt++ {
		cp := cloneConfig(cur)
		if addErr := source.AddSingleChannel(cp, w.channel); addErr != nil {
			return nil, observed, addErr
		}
		if st == nil {
			cp.Selected = w.selected
			return cp, observed, nil
		}
		prep, prepErr := store.PrepareConfigSaveNormalized(cp)
		if prepErr != nil {
			return nil, observed, fmt.Errorf("%s%s", w.saveFailed, prepErr.Error())
		}
		newRev, saveErr := st.SavePreparedConfigCAS(prep, cur.Rev)
		if saveErr == nil {
			cp.Selected = w.selected
			cp.Rev = newRev
			return cp, observed, nil
		}
		if !errors.Is(saveErr, store.ErrConfigConflict) {
			return nil, observed, fmt.Errorf("%s%s", w.saveFailed, saveErr.Error())
		}
		fresh, getErr := st.GetConfig(w.cfgID)
		if getErr != nil {
			return nil, observed, fmt.Errorf("%s", w.targetMissing)
		}
		fresh.NormalizeDefaults()
		fresh.Selected = w.selected
		cur, observed = fresh, fresh
		if !isConfigWritable(cur) {
			return nil, observed, fmt.Errorf("%s", w.notWritable)
		}
	}
	return nil, observed, fmt.Errorf("%s", w.busyRetry)
}

func (a *app) commitAddedChannelToConfig(cur *model.Config, ch model.Channel) bool {
	w := a.captureAddChannelWrite(cur, ch)
	if a.store != nil {
		finish, err := a.beginUIStoreWrite("保存失败：")
		if err != nil {
			a.channelFormError = err.Error()
			return false
		}
		defer finish()
		if !a.ensureConfigChannelsLoaded(cur.ID) {
			a.channelFormError = w.readFailed
			return false
		}
	}
	next, observed, err := runAddChannelCAS(a.store, cur, w)
	if observed != nil {
		*cur = *observed
		a.markConfigChannelsLoaded(cur.ID)
		a.bumpConfigRev(cur.ID)
	}
	if err != nil {
		a.channelFormError = err.Error()
		return false
	}
	*cur = *next
	a.markConfigChannelsLoaded(cur.ID)
	a.bumpConfigRev(cur.ID)
	prefix := i18n.T(a.settings.language, "已添加频道「")
	a.setNotice(prefix+ch.Name()+playerClosingQuote(prefix), false)
	return true
}

type addChannelWrite struct {
	cfgID, readFailed, targetMissing, notWritable, saveFailed, busyRetry string
	formGen                                                              uint64
	channel                                                              model.Channel
	selected                                                             bool
}

func runAddChannelWrite(st *store.Store, w addChannelWrite) (next, observed *model.Config, err error) {
	cur, err := st.GetConfig(w.cfgID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, fmt.Errorf("%s", w.targetMissing)
		}
		return nil, nil, fmt.Errorf("%s", w.readFailed)
	}
	cur.NormalizeDefaults()
	cur.Selected = w.selected
	if !isConfigWritable(cur) {
		return nil, nil, fmt.Errorf("%s", w.notWritable)
	}
	return runAddChannelCAS(st, cur, w)
}

func (a *app) commitAddedChannelToConfigAsync(cur *model.Config, ch model.Channel, onAdded func()) bool {
	name := ch.Name()
	w := a.captureAddChannelWrite(cur, ch)
	var next, observed *model.Config
	return a.runGuardedModalWrite(modalWriteAddChannel, "", w.formGen, &a.channelFormError, true,
		func() bool {
			return a.channelModalOpen && a.channelModalCfgID == w.cfgID && a.channelModalGen == w.formGen
		},
		func(st *store.Store, _ string) (err error) {
			next, observed, err = runAddChannelWrite(st, w)
			return err
		},
		func(lang string, formCurrent bool, err error) {
			target := a.findConfigByID(w.cfgID)
			if err != nil {
				if observed != nil && target != nil && observed.Rev > target.Rev {
					observed.Selected, observed.Seq = target.Selected, target.Seq
					*target = *observed
					a.markConfigChannelsLoaded(w.cfgID)
					a.bumpConfigRev(w.cfgID)
				}
				if formCurrent {
					a.channelFormError = err.Error()
				}
				return
			}
			if target != nil && next != nil && next.Rev >= target.Rev {
				next.Selected, next.Seq = target.Selected, target.Seq
				*target = *next
				a.markConfigChannelsLoaded(w.cfgID)
				a.bumpConfigRev(w.cfgID)
			}
			if formCurrent {
				if onAdded != nil {
					onAdded()
				} else {
					a.closeAddChannelModal()
				}
			}
			prefix := i18n.T(lang, "已添加频道「")
			a.setNotice(prefix+name+playerClosingQuote(prefix), false)
		})
}

// isHLSSingleStreamSnippet reports whether a pasted batch body is one HLS
// media/master playlist (an #EXTM3U header plus a recognized #EXT-X- tag)
// rather than an IPTV channel list. The batch modal bypasses
// source.AddBatchChannels, which owns this guard for playlist imports; without
// it every segment of a pasted .m3u8 was added as a channel.
func isHLSSingleStreamSnippet(raw string) bool {
	text := strings.TrimSpace(m3u.DecodeToUTF8([]byte(raw)))
	const header = "#EXTM3U"
	if len(text) < len(header) || !strings.EqualFold(text[:len(header)], header) {
		return false
	}
	for _, line := range strings.Split(text, "\n") {
		if source.IsHLSDirective(line) {
			return true
		}
	}
	return false
}

func (a *app) submitBatchChannelsAsync() {
	defer a.publishUI(changeModal | changeCatalog | changeNotices)
	if a.channelModalBusy || a.addChannelModalWriteInFlight() {
		return
	}
	tr := i18n.Translator(a.settings.language)
	cur := a.findConfigByID(a.channelModalCfgID)
	if cur == nil {
		a.channelFormError = tr("目标配置不存在")
		return
	}
	if !isConfigWritable(cur) {
		a.channelFormError = tr("仅本地配置和空白配置支持手动添加频道")
		return
	}
	snippet := a.chFormBatchText
	if strings.TrimSpace(snippet) == "" {
		a.channelFormError = tr("请先粘贴 M3U 或 TXT 频道内容")
		return
	}
	if isHLSSingleStreamSnippet(snippet) {
		// Matches the wording source.AddBatchChannels uses for the same input, so
		// batch-add and playlist import reject an HLS stream identically.
		a.channelFormError = tr("输入内容为单个 HLS 流而非频道列表")
		return
	}
	cfgID, myGen := cur.ID, a.channelModalGen
	startRev, epoch := a.configRevs[cfgID], a.storeEpoch.Load()
	st, beforeRead := a.store, a.testBeforeStoreWrite
	var base *model.Config
	if st == nil {
		base = shallowCloneConfig(cur)
	}
	if !a.beginModalWrite(modalWriteAddChannel, myGen) {
		return
	}
	formCurrent := func() bool {
		return a.channelModalOpen && a.channelModalCfgID == cfgID && a.channelModalGen == myGen
	}
	fail := func(err error) {
		a.endModalWrite(modalWriteAddChannel, myGen)
		if formCurrent() {
			a.channelModalBusy = false
			a.channelFormError = err.Error()
		}
	}
	conflict := errors.New(tr("目标配置在保存期间已变更或被删除，请重试"))
	if st != nil && !a.beginStoreWrite() {
		fail(errors.New(tr("应用正在退出")))
		return
	}
	a.channelFormError = ""
	a.channelModalBusy = true

	run := func() {
		var addedCount int
		var prepared *store.PreparedConfigSave
		prepare := func() error {
			if st != nil {
				defer a.endStoreWrite()
				if beforeRead != nil {
					beforeRead()
				}
			}
			res, err := m3u.ParseString(snippet)
			if err != nil {
				return err
			}
			if st != nil {
				// The UI may hold only a lazy summary or an older playlist revision.
				base, err = func() (*model.Config, error) {
					a.storeRestoreMu.RLock()
					defer a.storeRestoreMu.RUnlock()
					if a.storeEpoch.Load() != epoch || a.storeRestorePending.Load() {
						return nil, store.ErrConfigConflict
					}
					return st.GetConfig(cfgID)
				}()
				if errors.Is(err, store.ErrConfigConflict) {
					return err
				}
				if errors.Is(err, sql.ErrNoRows) {
					return errors.New(tr("目标配置不存在或已被删除"))
				}
				if err != nil {
					return errors.New(tr("读取配置失败，请重试"))
				}
				if !isConfigWritable(base) {
					return errors.New(tr("仅本地配置和空白配置支持手动添加频道"))
				}
			}
			addedCount = len(res.Channels)
			base.Channels = append(base.Channels, res.Channels...)
			base.CategoryList = model.MergeCategoriesPreservingExisting(base.CategoryList, base.Channels)
			if st == nil {
				base.NormalizeDefaults()
				base.UpdatedAt = time.Now()
				return nil
			}
			prepared, err = store.PrepareConfigSave(base)
			if err != nil {
				return fmt.Errorf("%s%w", tr("保存准备失败："), err)
			}
			return nil
		}
		prepErr := prepare()
		publish := func(live *model.Config) {
			base.Selected, base.Seq = live.Selected, live.Seq
			*live = *base
			a.markConfigChannelsLoaded(cfgID)
			a.bumpConfigRev(cfgID)
		}
		succeed := func() {
			a.endModalWrite(modalWriteAddChannel, myGen)
			if formCurrent() {
				a.closeAddChannelModal()
			}
			a.setNotice(fmt.Sprintf(tr("已批量添加 %d 个频道"), addedCount), false)
			a.publishUI(changeModal | changeCatalog | changeNotices)
		}
		a.dispatchUI(changeModal|changeCatalog|changeNotices, func() {
			if !formCurrent() {
				a.endModalWrite(modalWriteAddChannel, myGen)
				return
			}
			if errors.Is(prepErr, store.ErrConfigConflict) {
				fail(conflict)
				return
			}
			if prepErr != nil {
				fail(prepErr)
				return
			}
			live := a.findConfigByID(cfgID)
			if live == nil || a.storeEpoch.Load() != epoch {
				fail(conflict)
				return
			}
			if !isConfigWritable(live) {
				fail(errors.New(tr("仅本地配置和空白配置支持手动添加频道")))
				return
			}
			if st == nil {
				if a.configRevs[cfgID] != startRev {
					fail(conflict)
					return
				}
				publish(live)
				succeed()
				return
			}
			if !a.beginStoreWrite() {
				fail(errors.New(tr("应用正在退出")))
				return
			}
			save := func() {
				newRev, saveErr := func() (int64, error) {
					defer a.endStoreWrite()
					// A batch prepared before a restore belongs to the old catalog.
					a.storeRestoreMu.RLock()
					defer a.storeRestoreMu.RUnlock()
					if a.storeEpoch.Load() != epoch || a.storeRestorePending.Load() {
						return 0, store.ErrConfigConflict
					}
					return st.SavePreparedConfigCAS(prepared, base.Rev)
				}()
				a.dispatchUI(changeModal|changeCatalog|changeNotices, func() {
					if errors.Is(saveErr, store.ErrConfigConflict) || a.storeEpoch.Load() != epoch {
						fail(conflict)
						return
					}
					if saveErr != nil {
						fail(fmt.Errorf("%s%w", tr("保存失败："), saveErr))
						return
					}
					live := a.findConfigByID(cfgID)
					if live == nil {
						fail(conflict)
						return
					}
					base.Rev = newRev
					if a.configRevs[cfgID] == startRev && live.Rev <= base.Rev {
						publish(live)
					} else if live.Rev < newRev {
						a.reloadConfigFromStoreAsync(cfgID, newRev)
					}
					succeed()
				})
			}
			if a.hasDispatcher() {
				go save()
			} else {
				save()
			}
		})
	}
	if a.hasDispatcher() {
		go run()
	} else {
		run()
	}
}

func (a *app) dismissDeleteConfirm() {
	a.deleteConfirmOpen = false
	a.deleteConfirmTarget = configDeleteTarget{}
	a.deleteConfirmCfgTitle = ""
	a.publishUI(changeModal)
}

func (a *app) confirmDeleteRequested() {
	if err := a.confirmConfigDelete(a.deleteConfirmTarget); err != nil {
		if errors.Is(err, store.ErrConfigConflict) {
			a.setNotice(a.locText("删除配置失败：")+err.Error(), true)
		} else {
			a.deleteConfirmOpen = true
		}
	}
	a.publishUI(changeModal | changeNotices)
}

func (a *app) mountDeleteConfirmModal(w *windowSignals, f *modalFormSignals) {
	tr := trFunc(w)
	mountConfirmAlertModal(w, "modal-delete-cfg", f.deleteOpen, a.dismissDeleteConfirm,
		func() string {
			prefix := i18n.TForLang(w.appearance.resolvedLang.Get(), "删除配置「")
			return prefix + f.deleteTitle.Get() + playerClosingQuote(prefix)
		},
		tr("删除后无法恢复，请问您确定删除该配置吗？"),
		tr("取消"), tr("确认删除"), a.confirmDeleteRequested)
}
func (a *app) mountLANUploadModal(w *windowSignals, f *modalFormSignals) {
	tr := trFunc(w)
	lobeModalKeyed("modal-lan-upload", w.modal.lanOpen, func() {
		if f.lanConfirmBusy.Peek() {
			w.modal.lanOpen.Set(true)
			return
		}
		a.stopLANUploadServer()
	}, func() {
		ui.Shortcut(ui.Cmd, ui.KeyEnter, func() {
			if a.lanPendingPrepared != nil && a.lanPendingSession == a.lanSessionID && !a.lanConfirmBusy {
				a.confirmPendingLANUpload()
			}
		})
		ui.DynamicOn(func() string { return string(w.appearance.resolvedLang.Get()) }, func(string) {
			pendingHeading := func() string {
				lang := string(w.appearance.resolvedLang.Get())
				if f.lanPendingQueueLen.Get() > 1 {
					return fmt.Sprintf(i18n.T(lang, "待确认导入（剩余 %d 份）：「%s」（%d 个频道）"),
						f.lanPendingQueueLen.Get(), f.lanPendingTitle.Get(), f.lanPendingCount.Get())
				}
				return fmt.Sprintf(i18n.T(lang, "待确认导入：「%s」（%d 个频道）"), f.lanPendingTitle.Get(), f.lanPendingCount.Get())
			}
			ui.Column().Style(a9ModalWidth(w, 460), s.Gap(12)).Children(func() {
				ui.Column().Style(s.Width(s.Fill), s.Gap(12), s.NoShrink(true)).Disabled(f.lanConfirmBusy).DimDisabled(false).Children(func() {
					lobeModalHeader(tr("局域网传源"), f.lanConfirmBusy.Get, "lan-close", tr("停止并关闭"), func() {
						a.stopLANUploadServer()
					})
				})
				ui.Show(func() bool { return f.lanError.Get() != "" }, func() {
					feedback.Alert(f.lanError, feedback.AlertProps{Type: feedback.Error})
				})
				ui.Show(func() bool { return f.lanURL.Get() != "" }, func() {
					ui.Text(tr("在同一局域网下的浏览器打开以下带临时令牌的地址上传 .m3u / .txt：")).
						Style(s.FontSize(12.5), a9SecondaryTextStyle())
					layout.Block(layout.BlockProps{Variant: layout.BlockFilled}).Style(s.Width(s.Fill), s.Padding(10, 12)).Children(func() {
						ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
							ui.Text(f.lanURL).Style(s.FontSize(12.5), s.FontWeight(600), s.Font("monospace"), a9PrimaryTextStyle(), s.Grow(1), s.MinWidth(s.Px(0))).Selectable()
							action.CopyButton(f.lanURL, action.CopyButtonProps{Size: theme.Small}).Style(s.NoShrink(true))
						})
					})
					ui.Text(f.lanStatus).Style(s.FontSize(12), a9DescriptionTextStyle())
				})
				ui.Show(f.lanPending.Get, func() {
					layout.Block(layout.BlockProps{Variant: layout.BlockOutlined}).
						Style(s.Width(s.Fill), a9RadiusStyle(), s.Padding(12, 14), s.Gap(8), a9InfoFillBgStyle(), a9InfoBorderColorStyle()).
						Children(func() {
							ui.Text(pendingHeading).Style(s.FontSize(13), s.FontWeight(600), a9HeadingTextStyle())
						})
					renderChannelModalFooter(func() {
						confirmLabel := func() string {
							if f.lanConfirmBusy.Get() {
								return i18n.TForLang(w.appearance.resolvedLang.Get(), "正在导入...")
							}
							return i18n.TForLang(w.appearance.resolvedLang.Get(), "确认导入")
						}
						lobeButton(tr("忽略"), action.ButtonProps{Variant: action.Default, Size: theme.Small}, f.lanConfirmBusy.Get).
							OnClick(a.discardPendingLANUpload)
						lobeButton(confirmLabel, action.ButtonProps{Variant: action.Primary, Size: theme.Small}, f.lanConfirmBusy.Get).
							OnClick(a.confirmPendingLANUpload)
					})
				})
			})
		})
	})
}

func (a *app) closeEditChannelModal() {
	a.editChModalOpen = false
	a.bumpEditChannelModalGen()
	a.clearModalWrites(modalWriteEditChannel)
	a.clearFavoriteEditSnapshot()
	a.bumpChannelFormRev()
	a.publishUI(changeModal)
}

func (a *app) mountEditChannelModal(w *windowSignals, f *modalFormSignals) {
	tr := trFunc(w)
	lobeModalKeyed("modal-edit-ch", w.modal.editChannelOpen, func() {
		// A save in flight owns the sheet, as in the Add Channel and LAN sheets:
		// a stray backdrop click or Escape must not strand the write.
		if f.chBusy.Peek() {
			w.modal.editChannelOpen.Set(true)
			return
		}
		a.closeEditChannelModal()
	}, func() {
		ui.Shortcut(ui.Cmd, ui.KeyEnter, a.saveEditedChannel)
		ui.DynamicOn(func() string { return string(w.appearance.resolvedLang.Get()) }, func(string) {
			langNow := func(key string) string { return i18n.TForLang(w.appearance.resolvedLang.Peek(), key) }
			nameBad := cfgErrMatches(w, f.chError, "频道名称不能为空")
			urlBad := cfgErrMatches(w, f.chError, "请输入有效的直播流地址（http/https/rtsp/rtmp/rtp 等）")
			fusionBad := cfgErrMatches(w, f.chError, "请填写有效的视频流地址与音频流地址")
			videoDelayBad := cfgErrMatches(w, f.chError, "视频延迟必须为整数（毫秒）")
			audioDelayBad := cfgErrMatches(w, f.chError, "音频延迟必须为整数（毫秒）")
			tvgShiftBad := cfgErrMatches(w, f.chError, "EPG 时区偏移必须为 -168 至 +168 之间的数字（小时）")
			otherErr := func() bool {
				return f.chError.Get() != "" && !nameBad() && !urlBad() && !fusionBad() &&
					!videoDelayBad() && !audioDelayBad() && !tvgShiftBad()
			}
			overhead := float32(180)
			if f.chEditIsFav.Peek() {
				overhead = 252
			}
			maxBody := a9BodyMaxHeight(w, 310, overhead, 140, otherErr)
			submit := a.saveEditedChannel

			ui.Column().Style(a9ClampedWidth(w, 500, 320, 48), s.Gap(12)).Children(func() {
				ui.DynamicOn(f.chEditIsFav.Get, func(fav bool) {
					if fav {
						renderChannelModalTitle(langNow("编辑收藏频道"))
						return
					}
					renderChannelModalTitle(langNow("编辑频道"))
				})
				ui.Show(f.chEditIsFav.Get, func() {
					feedback.Alert(tr("修改仅保存到收藏，不影响来源配置中的频道"), feedback.AlertProps{Type: feedback.Info})
				})
				ui.Show(otherErr, func() {
					feedback.Alert(f.chError, feedback.AlertProps{Type: feedback.Error})
				})

				layout.ScrollArea(layout.ScrollAreaProps{}, func() {
					ui.Column().Style(s.Width(s.Fill), s.Gap(10), s.Padding(2, 14, 6, 2)).Children(func() {
						ui.Field(langNow("频道名称 *"), func() {
							a.channelFormInput(f, f.chName, &a.chFormName, &a.editChName, staticStr(""), nameBad, submit)
						}).Error(errTextWhen(f.chError, nameBad))

						ui.Dynamic(func() {
							if f.chFusion.Get() {
								videoBad := func() bool {
									if !fusionBad() {
										return false
									}
									v, _ := a.validEditedFusionURLs(a.editChannelEditConfig(),
										strings.TrimSpace(f.chFusVideo.Get()), strings.TrimSpace(f.chFusAudio.Get()))
									return !v
								}
								audioBad := func() bool {
									if !fusionBad() {
										return false
									}
									_, aValid := a.validEditedFusionURLs(a.editChannelEditConfig(),
										strings.TrimSpace(f.chFusVideo.Get()), strings.TrimSpace(f.chFusAudio.Get()))
									return !aValid
								}
								ui.Field(langNow("融合视频流地址 *"), func() {
									a.channelFormInput(f, f.chFusVideo, &a.chFusionVideoURL, &a.editChFusionVideo, staticStr("https://..."), videoBad, submit)
								}).Error(errTextWhen(f.chError, videoBad))
								ui.Field(langNow("融合音频流地址 *"), func() {
									a.channelFormInput(f, f.chFusAudio, &a.chFusionAudioURL, &a.editChFusionAudio, staticStr("https://..."), audioBad, submit)
								}).Error(errTextWhen(f.chError, func() bool { return audioBad() && !videoBad() }))
								configFormFieldRow(w, func() {
									ui.Field(langNow("视频延迟 (ms)"), func() {
										a.channelFormInput(f, f.chVDelay, nil, &a.editChVideoDelay, staticStr("0"), videoDelayBad, submit)
									}).Error(errTextWhen(f.chError, videoDelayBad))
								}, func() {
									ui.Field(langNow("音频延迟 (ms)"), func() {
										a.channelFormInput(f, f.chADelay, nil, &a.editChAudioDelay, staticStr("0"), audioDelayBad, submit)
									}).Error(errTextWhen(f.chError, audioDelayBad))
								})
								return
							}
							label := langNow("频道链接 *")
							if !f.chEditIsFav.Peek() && a.editChOrigStalkerCmd != "" && a.editChOrigURL == "" {
								label = strings.TrimSuffix(label, " *")
							}
							ui.Field(label, func() {
								a.channelFormInput(f, f.chURL, &a.chFormURL, &a.editChURL, staticStr(""), urlBad, submit)
							}).Error(errTextWhen(f.chError, urlBad))
						})

						ui.Field(langNow("分组名称"), func() {
							a.channelFormInput(f, f.chGroup, &a.chFormGroup, &a.editChGroup, staticStr(""), staticBool(false), submit)
						})
						a.renderChannelSharedExtraFields(w, f, langNow, tr, submit, true, tvgShiftBad, &a.editChLogoRev, func() {
							a.renderEditChannelLogoImportButton(w)
						})
					})
				}).Style(s.Width(s.Fill), maxBody)

				renderChannelModalFooter(func() {
					action.Button(tr("取消"), action.ButtonProps{Variant: action.Default}).OnClick(a.closeEditChannelModal)
					lobeButton(tr("保存修改"), action.ButtonProps{Variant: action.Primary}, func() bool { return f.chBusy.Get() }).
						OnClick(a.saveEditedChannel)
				})
			})
		})
	})
}

// renderEditChannelModal mounts the Edit Channel sheet for a standalone view.
func (a *app) renderEditChannelModal() {
	a.standaloneModalWindow(func(w *windowSignals, f *modalFormSignals) {
		a.mountEditChannelModal(w, f)
	})
}

// editChannelLogoImportScope snapshots, on the UI thread, the Edit Channel form an asynchronous
// logo import started from plus every localized string its picker and notices show. The worker
// never reads a.settings or the live form, so a language change, a close or a switch to another
// channel while the picker is up can neither race it nor let it write the wrong form.
type editChannelLogoImportScope struct {
	gen     uint64
	logoRev uint64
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

// renderEditChannelLogoImportButton renders the 导入本地台标... button in the
// Edit Channel modal's logo field.
func (a *app) renderEditChannelLogoImportButton(w *windowSignals) {
	tr := trFunc(w)
	btn := action.Button(tr("导入本地台标..."), action.ButtonProps{Variant: action.Default, Size: theme.Middle})
	btn.Tooltip(tr("从本地选择 png、jpg、jpeg 或 webp 图片，复制到内置台标目录"))
	btn.OnClick(func() {
		scope := a.captureEditChannelLogoImport()
		go a.importEditChannelLogoFromFile(scope)
	})
}

// captureEditChannelLogoImport records the form generation, channel identity and localized
// strings of an import, on the UI thread, before the blocking file picker starts.
func (a *app) captureEditChannelLogoImport() editChannelLogoImportScope {
	a.editChLogoRev++
	return editChannelLogoImportScope{
		gen:             a.editChannelModalGen(),
		logoRev:         a.editChLogoRev,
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

// importEditChannelLogoFromFile stages the image on the picker worker and
// publishes it only while the edited channel and name still match.
func (a *app) importEditChannelLogoFromFile(scope editChannelLogoImportScope) {
	if strings.TrimSpace(scope.chName) == "" {
		a.dispatchUI(changeModal|changeNotices, func() {
			a.setNotice(scope.noNameNotice, true)
		})
		return
	}
	paths, err := pickLogoFile(mygo.OpenDialogOptions{
		Parent:      scope.win,
		Title:       scope.pickerTitle,
		DefaultPath: defaultOpenDialogPath(),
		Filters: []mygo.FileFilter{
			{Name: scope.pickerFilter, Extensions: []string{"png", "jpg", "jpeg", "webp"}},
		},
	})
	if err != nil {
		a.dispatchUI(changeModal|changeNotices, func() {
			a.setNotice(scope.pickerErrPrefix+err.Error(), true)
		})
		return
	}
	if len(paths) == 0 {
		return
	}
	staged, dest, cleanup, applyErr := prepareCustomLogo(paths[0], scope.chName)
	a.dispatchUI(changeModal|changeNotices, func() {
		if cleanup != nil {
			defer cleanup()
		}
		if a.editChLogoRev != scope.logoRev {
			return
		}
		if !a.sameEditChannelLogoForm(scope) {
			a.setNotice(scope.staleNotice, true)
			return
		}
		if applyErr == nil {
			applyErr = a.publishCustomLogo(staged, dest)
		}
		if applyErr != nil {
			a.setNotice(scope.importErrPrefix+applyErr.Error(), true)
			return
		}
		a.editChLogo = dest
		a.setNotice(fmt.Sprintf(scope.successTemplate, filepath.Base(dest)), false)
		a.publishUI(changeModal)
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

// configAcceptsLocalChannelFiles reports whether cfg may point a channel at this device's
// filesystem. Only local and blank configs are the user's own device; a remote subscription,
// Xtream or Stalker source is untrusted input and must never be given a file:// URL or a bare
// local path, not even by preserving what an earlier row already held.
func configAcceptsLocalChannelFiles(cfg *model.Config) bool {
	if cfg == nil {
		return false
	}
	return cfg.Type == model.ConfigTypeLocal || cfg.Type == model.ConfigTypeBlank
}

// isValidEditableChannelURLForConfig only preserves file URLs owned by a local or blank config.
func isValidEditableChannelURLForConfig(cfg *model.Config, rawURL, origURL string) bool {
	if !configAcceptsLocalChannelFiles(cfg) {
		return m3u.IsSupportedStreamURL(rawURL)
	}
	return isValidEditableChannelURL(rawURL, origURL)
}

var (
	modalErrorUserinfo       = regexp.MustCompile(`(^|[\s"'/(<\[])([^@:/?#\s"'<>]+:[^/?#\s"'<>]+)@`)
	modalErrorSchemeUserinfo = regexp.MustCompile(`(://)[^@/?#\s"'<>]*@`)
	modalErrorXtreamPath     = regexp.MustCompile(`(?i)(/(?:live|timeshift|movie|series)/)[^/?#\s]+/[^/?#\s]+/`)
	modalErrorSecret         = regexp.MustCompile(`(?i)(^|[?&;\s"'(<\[])(username|user|password|passwd|pass|pwd|mac|token|access_token|refresh_token|id_token|auth_token|auth|sig|signature|secret|client_secret|private_key|key|apikey|api_key|api-key|access_key|access-key|session|cookie|ticket|credential)=[^&#;\s"'<>]*`)
	modalErrorAuthHeader     = regexp.MustCompile(`(?i)(^|[\r\n])([ \t]*(?:proxy-)?authorization[ \t]*:[ \t]*|[ \t]*(?:set-)?cookie[ \t]*:[ \t]*)[^\r\n]*`)
	modalErrorBearer         = regexp.MustCompile(`(?i)\b(bearer|basic)[ \t]+[A-Za-z0-9._~+/-]*[0-9=+/][A-Za-z0-9._~+/=-]*`)
)

// scrubModalErrorCredentials keeps a diagnostic readable while hiding the credentials that
// HTTP clients, proxy setup and source importers print in their error text: user:pass@ in a URL,
// a lone token as userinfo, Xtream username/password path segments,
// password/token/key style query parameters, and Authorization/Cookie/Bearer values.
func scrubModalErrorCredentials(s string) string {
	s = modalErrorSchemeUserinfo.ReplaceAllString(s, "${1}***@")
	s = modalErrorUserinfo.ReplaceAllString(s, "${1}***@")
	s = modalErrorXtreamPath.ReplaceAllString(s, "${1}***/***/")
	s = modalErrorSecret.ReplaceAllString(s, "${1}${2}=***")
	s = modalErrorAuthHeader.ReplaceAllString(s, "${1}${2}***")
	return modalErrorBearer.ReplaceAllString(s, "${1} ***")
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
	setOrDel(model.KeyTvgShift, a.editChTvgShift)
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
	} else {
		// Submitting with fusion off must not leave the row's fusion-only fields behind:
		// a previously enabled channel would otherwise keep a stale paired stream.
		delete(ch, model.KeyIsFusion)
		delete(ch, model.KeyFusionVideo)
		delete(ch, model.KeyFusionAudio)
		delete(ch, model.KeyVideoDelay)
		delete(ch, model.KeyAudioDelay)
	}
}

func (a *app) applyRenamedChannelSideEffects(cfgID string, previous, current model.Channel, withCalibration bool) {
	a.preserveRenamedChannelASR(cfgID, previous, current)
	a.preserveRenamedChannelAudioTrack(cfgID, previous, current)
	if withCalibration {
		preserveRenamedChannelCalibration(a.store, cfgID, previous, current)
	}
	a.applyPlayerChannelEPGEdit(cfgID, previous, current)
}

func (a *app) captureChannelEditSnapshot(cur *model.Config) channelEditSnapshot {
	tr := func(key string) string { return i18n.T(a.settings.language, key) }
	return channelEditSnapshot{
		cfgID: cur.ID, editGen: a.editChannelModalGen(), entryID: a.editChEntryID, selected: cur.Selected,
		origName: a.editChOrigName, origGroup: a.editChOrigGroup, origTvgID: a.editChOrigTvgID, origLogo: a.editChOrigLogo,
		origStalkerPortal: a.stalkerFallbackPortalForChannel(a.editChOrigSnap), origSnap: a.editChOrigSnap.Clone(),
		newTvgID: a.editChTvgID, newTvgName: a.editChTvgName, newTvgShift: a.editChTvgShift, newLogo: a.editChLogo,
		newUA: a.editChUA, newReferer: a.editChReferer, newHeaders: a.editChHeaders,
		newCatchup: a.editChCatchup, newCatchupSource: a.editChCatchupSource,
		newHTTPProxy: a.editChHTTPProxy, newSOCKS5Proxy: a.editChSOCKS5Proxy,
		isFusion: a.editChIsFusion, fusionVideo: a.editChFusionVideo, fusionAudio: a.editChFusionAudio,
		videoDelay: a.editChVideoDelay, audioDelay: a.editChAudioDelay,
		msgs: channelEditMessages{
			readFailed: tr("读取配置失败，请重试"), targetMissing: tr("目标配置不存在或已被删除"),
			channelGone:   tr("目标频道在刷新后已变更或被移除，请关闭后重新选择"),
			changedDuring: tr("目标频道在刷新后已变更，请关闭后重新编辑"),
			remoteLocal:   tr("远程直播源不允许访问本地文件路径"),
			saveFailed:    tr("保存失败："), busyRetry: tr("目标配置正在被其他操作修改，请重试"),
			updatedPrefix: tr("已更新频道「"),
		},
	}
}

func applyChannelEditToClone(
	cur *model.Config, w channelEditSnapshot, form channelEditForm, fallbackPortal func(model.Channel) string,
) (*model.Config, int, model.Channel, error) {
	cp := cloneConfig(cur)
	idx := -1
	for i, ch := range cp.Channels {
		if ch.EntryID() == w.entryID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, -1, nil, fmt.Errorf("%s", w.msgs.channelGone)
	}
	ch, orig := cp.Channels[idx], w.origSnap
	prevURL, prevHeaders := ch.URL(), ch[model.KeyHTTPHeader]
	hadStalker := hasStalkerRouteMetadata(ch) || hasStalkerRouteMetadata(orig)
	nameOK := channelMergeField(ch, model.KeyName, ch.Name(), w.origName, form.name, false)
	fusionOK, urlChanged := false, false
	if nameOK {
		fusionOK, urlChanged = mergeEditedFusionFields(ch, orig, prevURL, channelFusionEdit{
			submitted: w.isFusion, url: form.rawURL, video: w.fusionVideo, audio: w.fusionAudio,
			videoDelay: w.videoDelay, audioDelay: w.audioDelay,
		})
	}
	ok := nameOK && fusionOK &&
		channelMergeField(ch, model.KeyGroupTitle, ch.Group(), w.origGroup, form.group, false) &&
		channelMergeField(ch, model.KeyTvgID, ch[model.KeyTvgID], w.origTvgID, w.newTvgID, true) &&
		channelMergeField(ch, model.KeyTvgName, ch[model.KeyTvgName], orig[model.KeyTvgName], w.newTvgName, true) &&
		channelMergeField(ch, model.KeyTvgShift, ch[model.KeyTvgShift], orig[model.KeyTvgShift], w.newTvgShift, true) &&
		channelMergeField(ch, model.KeyTvgLogo, ch[model.KeyTvgLogo], w.origLogo, w.newLogo, true) &&
		channelMergeField(ch, model.KeyHTTPUserAgent, ch[model.KeyHTTPUserAgent], orig[model.KeyHTTPUserAgent], w.newUA, true) &&
		channelMergeField(ch, model.KeyHTTPReferrer, ch[model.KeyHTTPReferrer], orig[model.KeyHTTPReferrer], w.newReferer, true) &&
		channelMergeField(ch, model.KeyHTTPHeader, ch[model.KeyHTTPHeader], orig[model.KeyHTTPHeader], w.newHeaders, true) &&
		channelMergeField(ch, model.KeyCatchup, ch[model.KeyCatchup], orig[model.KeyCatchup], w.newCatchup, true) &&
		channelMergeField(ch, model.KeyCatchupSource, ch[model.KeyCatchupSource], orig[model.KeyCatchupSource], w.newCatchupSource, true) &&
		channelMergeField(ch, model.KeyHTTPProxy, ch[model.KeyHTTPProxy], orig[model.KeyHTTPProxy], w.newHTTPProxy, true) &&
		channelMergeField(ch, model.KeySOCKS5Proxy, ch[model.KeySOCKS5Proxy], orig[model.KeySOCKS5Proxy], w.newSOCKS5Proxy, true)
	if !ok {
		return nil, -1, nil, fmt.Errorf("%s", w.msgs.changedDuring)
	}
	if urlChanged && hadStalker {
		portal := w.origStalkerPortal
		if fallbackPortal != nil {
			if p := fallbackPortal(ch); p != "" {
				portal = p
			}
		}
		clearStalkerRouteMetadataForReplacement(cp, ch, orig, portal, prevHeaders, w.newReferer, w.newHeaders)
	}
	if !configAcceptsLocalChannelFiles(cp) && !remoteEditedChannelURLsValid(ch, orig) {
		return nil, -1, nil, fmt.Errorf("%s", w.msgs.remoteLocal)
	}
	if strings.TrimSpace(ch[model.KeyCatchupSource]) != "" && strings.TrimSpace(ch[model.KeyCatchup]) == "" {
		ch[model.KeyCatchup] = "default"
	}
	recordChannelEPGOverrides(ch, orig, w.newTvgID, w.newTvgShift)
	ch.RecomputeKey()
	cp.Channels[idx] = ch
	cp.CategoryList = model.MergeCategoriesPreservingExisting(cp.CategoryList, cp.Channels)
	cp.NormalizeDefaults()
	return cp, idx, ch, nil
}
func (a *app) editChannelEditConfig() *model.Config {
	if a.editChIsFav || strings.TrimSpace(a.editChCfgID) == "" {
		return nil
	}
	return a.findConfigByID(a.editChCfgID)
}

func (a *app) preserveRenamedChannelASR(cfgID string, previous, current model.Channel) {
	if previous == nil || current == nil || previous.Key() == current.Key() {
		return
	}
	key := channelPreferenceEntryKey(cfgID, current)
	if a.channelASRModelMap[key] == "" &&
		a.updateChannelASRPreference(key, a.channelASRModelMap[previous.Key()]) {
		a.persistChannelPreferenceMap(kvKeyChannelASRModels, a.channelASRModelMap)
	}
}

// preserveRenamedChannelAudioTrack moves a legacy name-keyed audio track choice
// onto the channel's stable entry key when the channel itself is renamed.
func (a *app) preserveRenamedChannelAudioTrack(cfgID string, previous, current model.Channel) {
	if previous == nil || current == nil || previous.Key() == current.Key() {
		return
	}
	key := channelPreferenceEntryKey(cfgID, current)
	if _, ok := a.channelAudioTrackMap[key]; ok {
		return
	}
	idx, ok := a.channelAudioTrackMap[previous.Key()]
	if !ok || idx < 0 {
		return
	}
	if a.channelAudioTrackMap == nil {
		a.channelAudioTrackMap = make(map[string]int)
	}
	a.channelAudioTrackMap[key] = idx
	a.persistChannelPreferenceMap(kvKeyChannelAudioTrks, a.channelAudioTrackMap)
}

func preserveRenamedChannelCalibration(st *store.Store, cfgID string, previous, current model.Channel) {
	if st == nil || previous == nil || current == nil {
		return
	}
	oldKey, newKey := previous.Key(), current.Key()
	if oldKey == newKey || source.RouteFingerprint(previous) != source.RouteFingerprint(current) {
		return
	}
	cal, ok, err := st.GetFusionCalibration(oldKey)
	if err != nil || !ok {
		return
	}
	stableKey := channelPreferenceEntryKey(cfgID, current)
	if stableKey != newKey {
		if saved, exists, _ := st.GetFusionCalibration(stableKey); exists && !saved.UpdatedAt.Before(cal.UpdatedAt) {
			cal = saved
		} else {
			cal.ChannelKey = stableKey
			_ = st.SaveFusionCalibration(cal)
		}
	}
	cal.ChannelKey = newKey
	_ = st.SaveFusionCalibration(cal)
}

func remoteEditedChannelURLsValid(ch, original model.Channel) bool {
	commandOnly := ch.URL() == "" && original.URL() == "" &&
		original[model.KeyStalkerCmd] != "" && ch[model.KeyStalkerCmd] == original[model.KeyStalkerCmd]
	return (commandOnly || m3u.IsSupportedStreamURL(ch.URL())) &&
		(ch[model.KeyFusionVideo] == "" || m3u.IsSupportedStreamURL(ch[model.KeyFusionVideo])) &&
		(ch[model.KeyFusionAudio] == "" || m3u.IsSupportedStreamURL(ch[model.KeyFusionAudio]))
}

func (a *app) validEditedChannelURL(cfg *model.Config, rawURL string) bool {
	origURL := strings.TrimSpace(a.editChOrigURL)
	if rawURL == origURL {
		if rawURL == "" && a.editChOrigStalkerCmd != "" {
			return true
		}
		if a.editChIsFav && isValidEditableChannelURL(rawURL, origURL) {
			return true
		}
	}
	return isValidEditableChannelURLForConfig(cfg, rawURL, origURL)
}

func (a *app) validEditedFusionURLs(cfg *model.Config, video, audio string) (videoValid, audioValid bool) {
	originalVideo := a.editChOrigSnap[model.KeyFusionVideo]
	if strings.TrimSpace(originalVideo) == "" {
		originalVideo = a.editChOrigURL
	}
	valid := func(raw, original string) bool {
		original = strings.TrimSpace(original)
		if a.editChIsFav && raw == original && isValidEditableChannelURL(raw, original) {
			return true
		}
		return isValidEditableChannelURLForConfig(cfg, raw, original)
	}
	return valid(video, originalVideo), valid(audio, a.editChOrigSnap[model.KeyFusionAudio])
}

func validateTVGShiftInput(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return true
	}
	_, ok := epg.ParseTVGShift(raw)
	return ok
}

func (a *app) saveEditedChannel() {
	defer a.publishUI(changeModal | changeCatalog | changeNotices)
	if a.editChannelModalWriteInFlight() {
		return
	}
	a.editChError = ""
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	name := strings.TrimSpace(a.editChName)
	rawURL := strings.TrimSpace(a.editChURL)
	editCfg := a.editChannelEditConfig()
	if name == "" {
		a.editChError = tr("频道名称不能为空")
		return
	}
	if a.editChIsFusion {
		vid := strings.TrimSpace(a.editChFusionVideo)
		aud := strings.TrimSpace(a.editChFusionAudio)
		if editCfg != nil && !configAcceptsLocalChannelFiles(editCfg) {
			_, videoIsFile := model.LocalFileURL(vid, nil)
			_, audioIsFile := model.LocalFileURL(aud, nil)
			if videoIsFile || audioIsFile {
				a.editChError = tr("远程直播源不允许访问本地文件路径")
				return
			}
		}
		if videoValid, audioValid := a.validEditedFusionURLs(editCfg, vid, aud); !videoValid || !audioValid {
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
	} else if !a.validEditedChannelURL(editCfg, rawURL) {
		a.editChError = tr("请输入有效的直播流地址（http/https/rtsp/rtmp/rtp 等）")
		return
	}
	if strings.TrimSpace(a.editChTvgShift) != strings.TrimSpace(a.editChOrigSnap[model.KeyTvgShift]) &&
		!validateTVGShiftInput(a.editChTvgShift) {
		a.editChError = tr("EPG 时区偏移必须为 -168 至 +168 之间的数字（小时）")
		return
	}
	if msg := a.validateChannelFormExtras(a.editChHeaders, a.editChHTTPProxy, a.editChSOCKS5Proxy); msg != "" {
		a.editChError = msg
		return
	}
	group := strings.TrimSpace(a.editChGroup)
	if group == "" {
		group = model.DefaultUncategorizedGroup
	}
	// Imported channels can carry a legacy group with a separator or quote. Only
	// validate a group this edit actually changes, so renaming such a channel
	// without touching its group still succeeds.
	if group != model.DefaultUncategorizedGroup &&
		(a.editChOrigSnap == nil || group != a.editChOrigSnap.Group()) {
		validated, groupErr := a.validateChannelFormGroup(a.editChGroup)
		if groupErr != "" {
			a.editChError = groupErr
			return
		}
		group = validated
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
		origFusion := channelEditFusionActive(expected.Channel)
		baseline := fusionVideoBaselineFor(expected.Channel, origFusion)
		urlChanged := rawURL != strings.TrimSpace(expected.Channel[model.KeyURL])
		if a.editChIsFusion {
			urlChanged = rawURL != baseline.effective
		}
		if urlChanged && hasStalkerRouteMetadata(expected.Channel) {
			fallbackPortal := a.stalkerFallbackPortalForChannel(expected.Channel)
			clearStalkerRouteMetadataForReplacement(
				nil,
				updated,
				expected.Channel,
				fallbackPortal,
				expected.Channel[model.KeyHTTPHeader],
				a.editChReferer,
				a.editChHeaders,
			)
		}
		newKey := updated.RecomputeKey()
		updated[model.KeyEntryID] = newKey
		updatedFav := model.Favorite{
			Key:       newKey,
			Channel:   updated,
			Seq:       expected.Seq,
			CreatedAt: expected.CreatedAt,
		}
		if a.store != nil {
			// Persist the checked favorite edit on a worker and close its form on completion.
			if a.runsModalWritesAsync() {
				a.saveFavoriteCheckedAsync(a.editChOrigKey, expected, updatedFav, a.editChannelModalGen())
				return
			}
			finish, err := a.beginUIStoreWrite("保存失败：")
			if err != nil {
				a.editChError = err.Error()
				return
			}
			defer finish()
			if err := a.saveFavoriteChecked(a.editChOrigKey, expected, updatedFav); err != nil {
				_ = a.reloadFavoritesFromStore()
				a.editChError = a.formatFavoriteSaveError(a.settings.language, err)
				return
			}
			_ = a.reloadFavoritesFromStore()
		} else {
			var merged []model.Favorite
			for i, f := range a.favorites {
				if i == idx {
					merged = append(merged, updatedFav)
				} else if f.Key != newKey {
					merged = append(merged, f)
				}
			}
			a.favorites = merged
			a.favoritesRev++
			a.rebuildFavoriteIndex()
		}
		a.applyRenamedChannelSideEffects("", expected.Channel, updated, true)
		a.favSelectedID = newKey
		a.editChModalOpen = false
		a.clearFavoriteEditSnapshot()
		prefix := tr("已更新收藏频道「")
		a.setNotice(prefix+name+playerClosingQuote(prefix), false)
		return
	}

	cur := a.findConfigByID(a.editChCfgID)
	if cur == nil {
		a.editChError = tr("目标配置不存在或已被删除")
		return
	}
	form := channelEditForm{name: name, rawURL: rawURL, group: group}
	if a.runsModalWritesAsync() {
		a.saveEditedChannelAsync(cur, form)
		return
	}
	if a.store != nil {
		finish, err := a.beginUIStoreWrite("保存失败：")
		if err != nil {
			a.editChError = err.Error()
			return
		}
		defer finish()
		if !a.ensureConfigChannelsLoaded(cur.ID) {
			a.editChError = tr("读取配置失败，请重试")
			return
		}
	}

	w := a.captureChannelEditSnapshot(cur)
	for attempt := 0; attempt < 4; attempt++ {
		if attempt == 0 && a.configRevs[cur.ID] != a.editChConfigRev && a.store != nil {
			if fresh, err := a.store.GetConfig(cur.ID); err == nil {
				fresh.NormalizeDefaults()
				fresh.Selected = cur.Selected
				*cur = *fresh
				a.bumpConfigRev(cur.ID)
			}
		}
		cp, idx, ch, mergeErr := applyChannelEditToClone(cur, w, form, a.stalkerFallbackPortalForChannel)
		if mergeErr != nil {
			a.editChError = mergeErr.Error()
			return
		}
		if a.store == nil {
			previous := cur.Channels[idx]
			cp.Selected = cur.Selected
			*cur = *cp
			a.bumpConfigRev(cur.ID)
			a.applyRenamedChannelSideEffects(cur.ID, previous, ch, false)
			a.editChModalOpen = false
			prefix := w.msgs.updatedPrefix
			a.setNotice(prefix+name+playerClosingQuote(prefix), false)
			return
		}
		prep, prepErr := store.PrepareConfigSaveNormalized(cp)
		if prepErr != nil {
			a.editChError = w.msgs.saveFailed + prepErr.Error()
			return
		}
		newRev, err := a.store.SavePreparedConfigCAS(prep, cur.Rev)
		if err == nil {
			previous := cur.Channels[idx]
			cp.Selected = cur.Selected
			cp.Rev = newRev
			*cur = *cp
			a.bumpConfigRev(cur.ID)
			a.applyRenamedChannelSideEffects(cur.ID, previous, ch, true)
			a.editChModalOpen = false
			prefix := w.msgs.updatedPrefix
			a.setNotice(prefix+name+playerClosingQuote(prefix), false)
			return
		}
		if !errors.Is(err, store.ErrConfigConflict) {
			a.editChError = w.msgs.saveFailed + err.Error()
			return
		}
		fresh, getErr := a.store.GetConfig(cur.ID)
		if getErr != nil {
			a.editChError = w.msgs.targetMissing
			return
		}
		fresh.NormalizeDefaults()
		fresh.Selected = cur.Selected
		*cur = *fresh
		a.bumpConfigRev(cur.ID)
	}
	a.editChError = w.msgs.busyRetry
}

type channelEditForm struct {
	name, rawURL, group string
}

type channelEditSnapshot struct {
	cfgID, entryID                                                            string
	editGen                                                                   uint64
	selected, isFusion                                                        bool
	origName, origGroup, origTvgID, origLogo, origStalkerPortal               string
	origSnap                                                                  model.Channel
	newTvgID, newTvgName, newTvgShift, newLogo, newUA, newReferer, newHeaders string
	newCatchup, newCatchupSource, newHTTPProxy, newSOCKS5Proxy                string
	fusionVideo, fusionAudio, videoDelay, audioDelay                          string
	msgs                                                                      channelEditMessages
}

type channelEditMessages struct {
	readFailed, targetMissing, channelGone, changedDuring, remoteLocal, saveFailed, busyRetry, updatedPrefix string
}

func runChannelEditWrite(st *store.Store, w channelEditSnapshot, form channelEditForm) (next *model.Config, observed *model.Config, err error) {
	cur, err := st.GetConfig(w.cfgID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, fmt.Errorf("%s", w.msgs.targetMissing)
		}
		return nil, nil, fmt.Errorf("%s", w.msgs.readFailed)
	}
	cur.NormalizeDefaults()
	cur.Selected = w.selected
	for attempt := 0; attempt < 4; attempt++ {
		cp, idx, ch, mergeErr := applyChannelEditToClone(cur, w, form, nil)
		if mergeErr != nil {
			return nil, observed, mergeErr
		}
		prep, prepErr := store.PrepareConfigSaveNormalized(cp)
		if prepErr != nil {
			return nil, observed, fmt.Errorf("%s%s", w.msgs.saveFailed, prepErr.Error())
		}
		newRev, saveErr := st.SavePreparedConfigCAS(prep, cur.Rev)
		if saveErr == nil {
			preserveRenamedChannelCalibration(st, cp.ID, cur.Channels[idx], ch)
			cp.Selected = w.selected
			cp.Rev = newRev
			return cp, cur, nil
		}
		if !errors.Is(saveErr, store.ErrConfigConflict) {
			return nil, observed, fmt.Errorf("%s%s", w.msgs.saveFailed, saveErr.Error())
		}
		fresh, getErr := st.GetConfig(w.cfgID)
		if getErr != nil {
			return nil, observed, fmt.Errorf("%s", w.msgs.targetMissing)
		}
		fresh.NormalizeDefaults()
		fresh.Selected = w.selected
		cur, observed = fresh, fresh
	}
	return nil, observed, fmt.Errorf("%s", w.msgs.busyRetry)
}

// Keep the provider identity and explicit values together in the channel's
// string-map record. A flag also represents an intentional clearing of a field.
func recordChannelEPGOverrides(ch, original model.Channel, tvgID, tvgShift string) {
	idChanged := strings.TrimSpace(tvgID) != strings.TrimSpace(original[model.KeyTvgID])
	shiftChanged := strings.TrimSpace(tvgShift) != strings.TrimSpace(original[model.KeyTvgShift])
	if !idChanged && !shiftChanged {
		return
	}
	if ch[model.KeyEPGProviderSeed] == "" {
		ch[model.KeyEPGProviderSeed] = original.EntryIdentitySeed()
	}
	if idChanged {
		ch[model.KeyManualTvgID] = "1"
	}
	if shiftChanged {
		ch[model.KeyManualTvgShift] = "1"
	}
}

func copyChannelEPGField(dst, src model.Channel, key string) {
	if value, ok := src[key]; ok {
		dst[key] = value
	} else {
		delete(dst, key)
	}
}

// channelMergeField is the Edit Channel 3-way field merge, shared by the synchronous and the
// asynchronous save: a field the user changed is only written when the stored value still
// equals what the modal loaded, so a competing refresh is reported instead of clobbered.
func channelMergeField(ch model.Channel, key, curVal, origVal, newVal string, optional bool) bool {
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

// channelEditFusionActive reports whether the Edit Channel modal presents ch as a fusion
// channel: the canonical flag, or a legacy row that still carries an independent audio stream.
func channelEditFusionActive(ch model.Channel) bool {
	return strings.TrimSpace(ch[model.KeyIsFusion]) == "1" || strings.TrimSpace(ch[model.KeyFusionAudio]) != ""
}

// channelFusionEdit is the fusion state the Edit Channel form submitted: the toggle, the
// fusion-only fields, and the single URL field the same form submits when the toggle is off.
type channelFusionEdit struct {
	submitted  bool
	url        string
	video      string
	audio      string
	videoDelay string
	audioDelay string
}

// fusionVideoBaseline is the video state the Edit Channel modal loaded, kept as the two raw
// copies so each stored key can be compared against the exact value it held when the form
// opened. effective is the single logical video the modal presented.
type fusionVideoBaseline struct {
	origFusion bool   // whether the modal loaded the row as fusion
	rawURL     string // stored KeyURL
	fusionVid  string // stored KeyFusionVideo (only active when origFusion is true)
	effective  string // the one video the modal showed
}

// fusionVideoBaselineFor derives the baseline from the modal's snapshot of the stored row. A row
// the modal presented as plain has no fusion video baseline even when a leftover KeyFusionVideo
// is still stored: its logical video is KeyURL, and any fusion video present later on a refreshed
// fusion row is evaluated as a fresh concurrent value rather than compared against KeyURL.
func fusionVideoBaselineFor(orig model.Channel, origFusion bool) fusionVideoBaseline {
	rawURL := strings.TrimSpace(orig[model.KeyURL])
	fusionVid := strings.TrimSpace(orig[model.KeyFusionVideo])
	effective := fusionVid
	if !origFusion {
		fusionVid = ""
		effective = rawURL
	} else if effective == "" {
		// Legacy fusion rows keep their video only in KeyURL.
		effective = rawURL
	}
	return fusionVideoBaseline{
		origFusion: origFusion,
		rawURL:     rawURL,
		fusionVid:  fusionVid,
		effective:  effective,
	}
}

// hasStalkerRouteMetadata reports whether ch carries any Stalker portal resolution keys.
func hasStalkerRouteMetadata(ch model.Channel) bool {
	if ch == nil {
		return false
	}
	return strings.TrimSpace(ch[model.KeyStalkerCmd]) != "" ||
		strings.TrimSpace(ch[model.KeyStalkerPortal]) != "" ||
		strings.TrimSpace(ch[model.KeyStalkerMAC]) != "" ||
		strings.TrimSpace(ch[model.KeyStalkerEndpt]) != "" ||
		strings.TrimSpace(ch[model.KeyStalkerMediaType]) != "" ||
		strings.TrimSpace(ch[model.KeyStalkerSeries]) != ""
}

// stalkerFallbackPortalForChannel resolves the Stalker portal URL for a merged route
// whose owning member config is known via KeyMergeSourceID.
func (a *app) stalkerFallbackPortalForChannel(ch model.Channel) string {
	if a == nil || ch == nil {
		return ""
	}
	mergeSrcID := strings.TrimSpace(ch[model.KeyMergeSourceID])
	if mergeSrcID == "" {
		return ""
	}
	src := a.findConfigByID(mergeSrcID)
	if src == nil || src.Type != model.ConfigTypeStalker {
		return ""
	}
	if p := strings.TrimSpace(src.RemoteURL); p != "" {
		return p
	}
	if src.MetaData != nil {
		return strings.TrimSpace(src.MetaData["endpoint"])
	}
	return ""
}

func stalkerPortalURLForEdit(cfg *model.Config, ch, orig model.Channel, fallbackPortal string) string {
	for _, candidate := range []string{
		ch[model.KeyStalkerPortal],
		orig[model.KeyStalkerPortal],
		ch[model.KeyStalkerEndpt],
		orig[model.KeyStalkerEndpt],
	} {
		if s := strings.TrimSpace(candidate); s != "" {
			return s
		}
	}
	if cfg != nil && cfg.Type == model.ConfigTypeStalker {
		if s := strings.TrimSpace(cfg.RemoteURL); s != "" {
			return s
		}
		if cfg.MetaData != nil {
			if s := strings.TrimSpace(cfg.MetaData["endpoint"]); s != "" {
				return s
			}
		}
	}
	return strings.TrimSpace(fallbackPortal)
}

// clearStalkerRouteMetadata removes Stalker portal resolution keys when the user
// replaces a Stalker route's URL with a direct stream URL, so playback, casting,
// and M3U export honor the saved direct URL instead of calling create_link against
// the old portal.
func clearStalkerRouteMetadata(ch model.Channel) {
	if ch == nil {
		return
	}
	delete(ch, model.KeyStalkerCmd)
	delete(ch, model.KeyStalkerPortal)
	delete(ch, model.KeyStalkerMAC)
	delete(ch, model.KeyStalkerEndpt)
	delete(ch, model.KeyStalkerMediaType)
	delete(ch, model.KeyStalkerSeries)
}

// allChannelTargetsMatchOrigin reports whether ch has at least one playback URL
// (fusion-video, primary URL, or fusion-audio) and every populated target shares
// portalOrigin.
func allChannelTargetsMatchOrigin(ch model.Channel, portalOrigin string) bool {
	if portalOrigin == "" || ch == nil {
		return false
	}
	hasTarget := false
	check := func(raw string) bool {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return true
		}
		hasTarget = true
		return source.CanonicalOrigin(raw) == portalOrigin
	}
	return check(ch[model.KeyFusionVideo]) && check(ch.URL()) && check(ch[model.KeyFusionAudio]) && hasTarget
}

// clearStalkerRouteMetadataForReplacement clears Stalker resolution metadata and,
// when any populated playback target (primary URL, fusion-video, or fusion-audio)
// leaves the old Stalker portal's canonical origin (or the portal origin cannot
// be determined), strips materialized/inherited portal credential headers
// (Authorization, Cookie, Referer, API keys, etc.) that were not explicitly
// entered or modified by the user for the replacement URL.
func clearStalkerRouteMetadataForReplacement(
	cfg *model.Config,
	ch, orig model.Channel,
	fallbackPortal, prevHeaders, newReferer, newHeaders string,
) {
	if ch == nil {
		return
	}
	oldPortal := stalkerPortalURLForEdit(cfg, ch, orig, fallbackPortal)
	clearStalkerRouteMetadata(ch)

	portalOrigin := source.CanonicalOrigin(oldPortal)
	if allChannelTargetsMatchOrigin(ch, portalOrigin) {
		return
	}
	stripInheritedStalkerCredentials(ch, orig, prevHeaders, newReferer, newHeaders)
}

func stripInheritedStalkerCredentials(ch, orig model.Channel, prevHeaders, newReferer, newHeaders string) {
	if ch == nil {
		return
	}
	origRef := strings.TrimSpace(orig[model.KeyHTTPReferrer])
	if strings.TrimSpace(newReferer) == origRef {
		delete(ch, model.KeyHTTPReferrer)
	}
	rawCur := strings.TrimSpace(ch[model.KeyHTTPHeader])
	if rawCur == "" {
		return
	}
	curHdrs := source.ParseCustomHeaders(rawCur)
	if len(curHdrs) == 0 {
		return
	}
	origRawHdrs := strings.TrimSpace(orig[model.KeyHTTPHeader])
	userEditedHdrs := strings.TrimSpace(newHeaders) != origRawHdrs
	var filtered map[string]string
	if !userEditedHdrs {
		filtered = source.StripCredentialHeaders(curHdrs)
	} else {
		origHdrs := source.ParseCustomHeaders(origRawHdrs)
		prevHdrs := source.ParseCustomHeaders(strings.TrimSpace(prevHeaders))
		matchesInherited := func(name, val string) bool {
			val = strings.TrimSpace(val)
			for k, v := range origHdrs {
				if strings.EqualFold(strings.TrimSpace(k), name) && strings.TrimSpace(v) == val {
					return true
				}
			}
			for k, v := range prevHdrs {
				if strings.EqualFold(strings.TrimSpace(k), name) && strings.TrimSpace(v) == val {
					return true
				}
			}
			return false
		}
		for k, v := range curHdrs {
			if source.IsCredentialHeader(k) && matchesInherited(strings.TrimSpace(k), v) {
				continue
			}
			if filtered == nil {
				filtered = make(map[string]string, len(curHdrs))
			}
			filtered[k] = v
		}
	}
	if len(filtered) == 0 {
		delete(ch, model.KeyHTTPHeader)
		return
	}
	keys := make([]string, 0, len(filtered))
	for k := range filtered {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		return strings.Compare(strings.ToLower(a), strings.ToLower(b))
	})
	lines := make([]string, 0, len(keys))
	for _, k := range keys {
		if v := strings.TrimSpace(filtered[k]); v != "" {
			lines = append(lines, k+": "+v)
		} else {
			lines = append(lines, k+":")
		}
	}
	ch[model.KeyHTTPHeader] = strings.Join(lines, "\n")
}

// mergeEditedFusionFields applies 3-way merge to fusion toggle, paired video/audio URLs, and delays.
func mergeEditedFusionFields(ch, orig model.Channel, prevURL string, edit channelFusionEdit) (ok bool, urlChanged bool) {
	origFusion, curFusion := channelEditFusionActive(orig), channelEditFusionActive(ch)
	baseline := fusionVideoBaselineFor(orig, origFusion)
	mergedFusion := curFusion
	switch {
	case origFusion && !edit.submitted:
		mergedFusion = false
	case !origFusion && edit.submitted:
		mergedFusion = true
	}
	submittedVideo := edit.video
	if !edit.submitted {
		submittedVideo = edit.url
	}
	if !mergedFusion {
		delete(ch, model.KeyIsFusion)
		delete(ch, model.KeyFusionVideo)
		delete(ch, model.KeyFusionAudio)
		delete(ch, model.KeyVideoDelay)
		delete(ch, model.KeyAudioDelay)
		if origFusion && !curFusion && edit.submitted {
			if strings.TrimSpace(submittedVideo) != baseline.effective ||
				strings.TrimSpace(edit.audio) != strings.TrimSpace(orig[model.KeyFusionAudio]) ||
				strings.TrimSpace(edit.videoDelay) != strings.TrimSpace(orig[model.KeyVideoDelay]) ||
				strings.TrimSpace(edit.audioDelay) != strings.TrimSpace(orig[model.KeyAudioDelay]) {
				return false, false
			}
			return true, false
		}
		if !channelMergeField(ch, model.KeyURL, prevURL, orig[model.KeyURL], edit.url, false) {
			return false, false
		}
		return true, strings.TrimSpace(edit.url) != strings.TrimSpace(orig[model.KeyURL])
	}
	acceptedVideo, mergedOK := mergeEditedFusionVideo(baseline, curFusion,
		strings.TrimSpace(prevURL), strings.TrimSpace(ch[model.KeyFusionVideo]), submittedVideo)
	if !mergedOK {
		return false, false
	}
	ch[model.KeyIsFusion], ch[model.KeyURL] = "1", acceptedVideo
	if acceptedVideo == "" {
		delete(ch, model.KeyFusionVideo)
	} else {
		ch[model.KeyFusionVideo] = acceptedVideo
	}
	if !channelMergeField(ch, model.KeyFusionAudio, ch[model.KeyFusionAudio], orig[model.KeyFusionAudio], edit.audio, false) ||
		!channelMergeField(ch, model.KeyVideoDelay, ch[model.KeyVideoDelay], orig[model.KeyVideoDelay], edit.videoDelay, true) ||
		!channelMergeField(ch, model.KeyAudioDelay, ch[model.KeyAudioDelay], orig[model.KeyAudioDelay], edit.audioDelay, true) {
		return false, false
	}
	return true, strings.TrimSpace(submittedVideo) != baseline.effective
}

func resolveRefreshedFusionVideoPair(curRawURL, curFusionVid string) (string, bool) {
	switch {
	case curRawURL == "" && curFusionVid == "":
		return "", false
	case curFusionVid == "", curRawURL == curFusionVid:
		return curRawURL, true
	case curRawURL == "":
		return curFusionVid, true
	default:
		return "", false
	}
}

func mergeEditedFusionVideo(orig fusionVideoBaseline, curFusion bool, curRawURL, curFusionVid, submittedVid string) (string, bool) {
	curRawURL, curFusionVid, submittedVid = strings.TrimSpace(curRawURL), strings.TrimSpace(curFusionVid), strings.TrimSpace(submittedVid)
	var refreshedVid string
	switch {
	case !orig.origFusion && !curFusion:
		refreshedVid = curRawURL
	case !orig.origFusion && curFusion:
		var ok bool
		if refreshedVid, ok = resolveRefreshedFusionVideoPair(curRawURL, curFusionVid); !ok {
			return "", false
		}
	default:
		urlChanged, fusionVidChanged := curRawURL != orig.rawURL, curFusionVid != orig.fusionVid
		switch {
		case !urlChanged && !fusionVidChanged:
			refreshedVid = orig.effective
		case urlChanged && !fusionVidChanged:
			if refreshedVid = curRawURL; refreshedVid == "" {
				refreshedVid = curFusionVid
			}
		case !urlChanged && fusionVidChanged:
			if refreshedVid = curFusionVid; refreshedVid == "" {
				refreshedVid = curRawURL
			}
		default:
			var ok bool
			if refreshedVid, ok = resolveRefreshedFusionVideoPair(curRawURL, curFusionVid); !ok {
				return "", false
			}
		}
	}
	if submittedVid == orig.effective {
		return refreshedVid, true
	}
	if refreshedVid == orig.effective || refreshedVid == submittedVid {
		return submittedVid, true
	}
	return "", false
}

func (a *app) saveEditedChannelAsync(cur *model.Config, form channelEditForm) {
	w := a.captureChannelEditSnapshot(cur)
	var next, observed *model.Config
	a.runGuardedModalWrite(modalWriteEditChannel, "", w.editGen, &a.editChError, false,
		func() bool {
			return a.editChModalOpen && a.editChCfgID == w.cfgID && a.editChannelModalGen() == w.editGen
		},
		func(st *store.Store, _ string) (err error) {
			next, observed, err = runChannelEditWrite(st, w, form)
			return err
		},
		func(_ string, formCurrent bool, err error) {
			target := a.findConfigByID(w.cfgID)
			if observed != nil && target != nil && observed.Rev > target.Rev {
				observed.Selected, observed.Seq = target.Selected, target.Seq
				*target = *observed
				a.markConfigChannelsLoaded(w.cfgID)
				a.bumpConfigRev(w.cfgID)
			}
			if err != nil {
				if formCurrent {
					a.editChError = err.Error()
				}
				return
			}
			if target != nil && next != nil && next.Rev >= target.Rev {
				idx := findEntryIndex(next.Channels, w.entryID, false)
				if idx >= 0 {
					a.preserveRenamedChannelASR(w.cfgID, w.origSnap, next.Channels[idx])
					a.preserveRenamedChannelAudioTrack(w.cfgID, w.origSnap, next.Channels[idx])
				}
				next.Selected, next.Seq = target.Selected, target.Seq
				*target = *next
				a.markConfigChannelsLoaded(w.cfgID)
				a.bumpConfigRev(w.cfgID)
				if idx >= 0 {
					a.applyPlayerChannelEPGEdit(w.cfgID, w.origSnap, next.Channels[idx])
				}
			}
			if formCurrent {
				a.editChModalOpen = false
			}
			prefix := w.msgs.updatedPrefix
			a.setNotice(prefix+form.name+playerClosingQuote(prefix), false)
		})
}
