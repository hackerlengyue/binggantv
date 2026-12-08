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
	checking               bool
	kind                   source.SniffOutcomeKind
	detail                 string
	url                    string
	headers                map[string]string
	httpProxy, socks5Proxy string // explicit Quick Play route used to recognize this playlist
}

type appLinkProbes struct {
	mu        sync.Mutex
	add       modalLinkProbe
	addCtx    context.Context
	addCancel context.CancelFunc
	// addProbeSeq is the monotonic owner of the Add Config form's smart-link probe
	// (BUG-018). Every detect action and every submit that classifies the address takes
	// the next sequence; a callback whose sequence no longer matches belongs to a probe the
	// form has moved past, so its classification must not be applied.
	addProbeSeq uint64
	// addSubmitSeq is the sequence of the Add Config submit currently in flight, or 0 when
	// no submit owns the form. Only the owner clears addModalBusy for a classification.
	addSubmitSeq uint64
	quick        modalLinkProbe
	quickSeq     uint64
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
	// skipDetect records that the submit which raised this prompt had already been told not
	// to sniff the address (继续按订阅添加 / 仍按订阅添加). Honoring 仍然添加 must replay the
	// same no-sniff submit, or the duplicate dialog would bounce the user's explicit choice
	// back into the single-stream notice forever (BUG-019).
	skipDetect bool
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

func (a *app) mountDuplicateConfigAlert(w *windowSignals, f *modalFormSignals) {
	tr := trFunc(w)
	lobeModalKeyed("alert-dup-config", f.dupOpen, func() {
		a.dismissDuplicateConfig()
	}, func() {
		ui.DynamicOn(func() string { return string(w.appearance.resolvedLang.Get()) }, func(string) {
			title := func() string { return i18n.TForLang(w.appearance.resolvedLang.Get(), "已存在相同的配置") }
			message := func() string {
				return fmt.Sprintf(i18n.TForLang(w.appearance.resolvedLang.Get(), "配置「%s」已存在，仍然添加会创建一条重复的配置。确定继续吗？"), f.dupTitle.Get())
			}
			ui.Column().Style(a9ModalWidth(w, 420), s.Gap(12)).Children(func() {
				ui.Text(title).Style(s.FontSize(15), s.FontWeight(600), a9HeadingTextStyle())
				ui.Text(message).Style(s.FontSize(13), a9SecondaryTextStyle(), s.MinWidth(s.Percent(100)))
				ui.Row().Style(s.Width(s.Fill), s.Justify(s.End), s.Gap(8)).Children(func() {
					action.Button(tr("取消"), action.ButtonProps{Variant: action.Filled}).AutoFocus().OnClick(func() {
						f.dupOpen.Set(false)
						a.dismissDuplicateConfig()
					})
					action.Button(tr("仍然添加"), action.ButtonProps{Variant: action.Default}).Style(a9ErrorTextStyle()).OnClick(func() {
						f.dupOpen.Set(false)
						a.approveDuplicateConfig()
					})
				})
			})
		})
	})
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

// beginAddLinkProbe takes the next Add Config probe sequence, superseding whatever probe or
// submit owned the form before (BUG-018). Any callback still carrying an older sequence is
// stale and drops its result instead of overwriting the form.
func (a *app) beginAddLinkProbe() uint64 {
	p := a.linkProbes()
	p.mu.Lock()
	p.addProbeSeq++
	seq := p.addProbeSeq
	p.mu.Unlock()
	return seq
}

// beginAddConfigSubmit supersedes any in-flight link probe and claims the form's submit slot
// for this sequence, so only this submit may report a classification or clear the busy state.
func (a *app) beginAddConfigSubmit() uint64 {
	p := a.linkProbes()
	p.mu.Lock()
	p.addProbeSeq++
	p.addSubmitSeq = p.addProbeSeq
	if p.add.checking {
		p.add = modalLinkProbe{}
	}
	seq := p.addSubmitSeq
	p.mu.Unlock()
	return seq
}

// endAddConfigSubmit releases the submit slot when this sequence still owns it. A submit that
// a newer one already superseded leaves the newer slot alone.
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

// addLinkProbeOwner reports the current probe sequence and whether a submit is in flight.
func (a *app) addLinkProbeOwner() (seq uint64, submitting bool) {
	p := a.linkProbes()
	p.mu.Lock()
	seq, submitting = p.addProbeSeq, p.addSubmitSeq != 0
	p.mu.Unlock()
	return seq, submitting
}

// addLinkProbeOwnedBy reports whether seq still owns the Add Config form's link probe and no
// submit is in flight: the only state in which a standalone probe may report its outcome.
func (a *app) addLinkProbeOwnedBy(seq uint64) bool {
	p := a.linkProbes()
	p.mu.Lock()
	owned := p.addProbeSeq == seq && p.addSubmitSeq == 0
	p.mu.Unlock()
	return owned
}

// addSubmitOwnsForm reports whether seq is still the sequence that owns the form's probe and
// submit slots. Every submit completion checks this instead of addLinkProbeOwnedBy: the
// submit's own sequence is by definition the one holding addSubmitSeq.
func (a *app) addSubmitOwnsForm(seq, epoch uint64) bool {
	p := a.linkProbes()
	p.mu.Lock()
	owned := p.addProbeSeq == seq && p.addSubmitSeq == seq && epoch == a.storeEpoch.Load()
	p.mu.Unlock()
	return owned
}

// addConfigSubmitBlocked reports whether an Add Config submit is already running, in which
// case a second one (a double click, or an Enter shortcut racing the button) must be ignored:
// both would import the same address into two configs (BUG-018).
func (a *app) addConfigSubmitBlocked() bool {
	return a.addModalBusy || a.duplicateConfigPromptOpen()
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

// applyRemoteLinkOutcome reports a sniffer classification on the Add Subscription form.
// The UI caller checks ownership first. A submit releases its own busy state separately.
func (a *app) applyRemoteLinkOutcome(rawURL string, out source.SniffOutcome, failurePrefix string) {
	if strings.TrimSpace(a.formURL) != strings.TrimSpace(rawURL) {
		a.setAddLinkProbe(modalLinkProbe{})
		return
	}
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

// detectRemoteLinkAsync runs the smart-detect action: classify the typed address without
// importing it, so the user learns what it is before saving.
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
		a.formError = scrubModalErrorCredentials(clientErr.Error())
		return
	}
	sniffer := a.playlistSnifferForRequest(draft, raw, client)
	ctx := a.addConfigRequestContext()
	myGen := a.addModalGen
	epoch := a.storeEpoch.Load()
	requestFields := a.addProbeRequestFields()
	// Claim a fresh probe sequence: a submit that starts while this sniff is in flight takes
	// the next one, which makes this callback stale (BUG-018).
	myProbe := a.beginAddLinkProbe()

	a.formError = ""
	a.setAddLinkProbe(modalLinkProbe{checking: true, url: raw})
	go func() {
		out := sniffer.Sniff(ctx, raw, sniffHeaders, "")
		a.dispatchUI(changeModal, func() {
			if a.addModalGen != myGen || !a.addModalOpen || a.storeEpoch.Load() != epoch {
				return
			}
			// Drop the classification unless this probe still owns the form: a newer detect
			// action or an in-flight submit supersedes it, and a standalone probe must never
			// clobber the submit's busy flag or its error message.
			if !a.addLinkProbeOwnedBy(myProbe) {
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

// The a9* styles are built per mount, not shared as package-level theme.Style
// values: a value made outside a window binds to the first window that
// evaluates it, so two open sheets could paint the other window's tokens.
// Fresh helpers keep every sheet bound to the window that renders it.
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

func fieldError(invalid bool, message string) string {
	if invalid {
		return message
	}
	return ""
}

// cfgSetString, cfgSetBool and cfgSetFloat commit one config-form field to the
// canonical add or edit draft, depending on the form on screen, and clear that
// form's error message when it changes.
func (a *app) cfgSetString(f *modalFormSignals, sig *ui.Signal[string], add, edit *string) {
	if f.cfgMode.Peek() == 2 {
		if edit != nil {
			*edit = sig.Peek()
		}
		a.clearFormError(&a.editCfgError)
		return
	}
	if add != nil {
		*add = sig.Peek()
	}
	a.clearFormError(&a.formError)
}

func (a *app) cfgSetBool(f *modalFormSignals, sig *ui.Signal[bool], add, edit *bool) {
	if f.cfgMode.Peek() == 2 {
		if edit != nil {
			*edit = sig.Peek()
		}
		a.clearFormError(&a.editCfgError)
		return
	}
	if add != nil {
		*add = sig.Peek()
	}
	a.clearFormError(&a.formError)
}

func (a *app) cfgSetFloat(f *modalFormSignals, sig *ui.Signal[float64], add, edit *float64) {
	if f.cfgMode.Peek() == 2 {
		if edit != nil {
			*edit = sig.Peek()
		}
		a.clearFormError(&a.editCfgError)
		return
	}
	if add != nil {
		*add = sig.Peek()
	}
	a.clearFormError(&a.formError)
}

func (a *app) chSetString(f *modalFormSignals, sig *ui.Signal[string], add, edit *string) {
	if f.chMode.Peek() == 2 {
		if edit != nil {
			*edit = sig.Peek()
		}
		a.clearFormError(&a.editChError)
		return
	}
	if add != nil {
		*add = sig.Peek()
	}
	a.clearFormError(&a.channelFormError)
}

// addSet*, editSet* and chAddSet* commit fields that only one form owns, and
// stay put if the other form somehow owns the signals.
func (a *app) addSetString(f *modalFormSignals, sig *ui.Signal[string], add *string) {
	if f.cfgMode.Peek() == 2 || add == nil {
		return
	}
	*add = sig.Peek()
	a.clearFormError(&a.formError)
}

func (a *app) addSetBool(f *modalFormSignals, sig *ui.Signal[bool], add *bool) {
	if f.cfgMode.Peek() == 2 || add == nil {
		return
	}
	*add = sig.Peek()
	a.clearFormError(&a.formError)
}

func (a *app) addSetFloat(f *modalFormSignals, sig *ui.Signal[float64], add *float64) {
	if f.cfgMode.Peek() == 2 || add == nil {
		return
	}
	*add = sig.Peek()
	a.clearFormError(&a.formError)
}

func (a *app) editSetString(f *modalFormSignals, sig *ui.Signal[string], edit *string) {
	if f.cfgMode.Peek() != 2 || edit == nil {
		return
	}
	*edit = sig.Peek()
	a.clearFormError(&a.editCfgError)
}

func (a *app) chAddSetString(f *modalFormSignals, sig *ui.Signal[string], add *string) {
	if f.chMode.Peek() == 2 || add == nil {
		return
	}
	*add = sig.Peek()
	a.clearFormError(&a.channelFormError)
}

func (a *app) chAddSetFloat(f *modalFormSignals, sig *ui.Signal[float64], add *float64) {
	if f.chMode.Peek() == 2 || add == nil {
		return
	}
	*add = sig.Peek()
	a.clearFormError(&a.channelFormError)
}

func (a *app) clearFormError(err *string) {
	if err == nil || *err == "" {
		return
	}
	*err = ""
	a.publishUI(changeModal)
}

// fusionURLFieldBad reports whether raw is the fusion address the last submit error
// complained about. Addresses that do parse are never marked, so the red border follows
// the actual failure instead of sitting on the optional channel name.
func (a *app) fusionURLFieldBad(raw string) bool {
	return a.channelFormError == a.locText("请填写有效的视频流地址与音频流地址") &&
		!m3u.IsSupportedStreamURL(strings.TrimSpace(raw))
}

// fusionURLFieldError returns the helper text for the fusion video (audio=false) or audio
// field. General form errors are displayed independently from the address fields.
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
	if vidBad {
		return a.channelFormError
	}
	return ""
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

type addConfigFormDraftSnapshot struct {
	tab                int
	title              string
	url                string
	pasteText          string
	username           string
	password           string
	mac                string
	epgURL             string
	ua                 string
	referer            string
	headers            string
	proxyChoice        string
	autoRefresh        bool
	refreshMins        float64
	noPreview          bool
	autoRefreshPreview bool
	hideDelay          bool
	hideBuiltinLogo    bool
	hideGroup          bool
	fetchWithHeaders   bool
	mergeSelectedIDs   string
}

type addConfigDeepLinkBaseline struct {
	gen  uint64
	snap addConfigFormDraftSnapshot
}

var addConfigDeepLinkBaselines sync.Map // *app -> addConfigDeepLinkBaseline

func (a *app) currentAddConfigDraftSnapshot() addConfigFormDraftSnapshot {
	return addConfigFormDraftSnapshot{
		tab:                a.addTabIndex,
		title:              strings.TrimSpace(a.formTitle),
		url:                strings.TrimSpace(a.formURL),
		pasteText:          strings.TrimSpace(a.formPasteText),
		username:           strings.TrimSpace(a.formUsername),
		password:           strings.TrimSpace(a.formPassword),
		mac:                strings.TrimSpace(a.formMAC),
		epgURL:             strings.TrimSpace(a.formEPGURL),
		ua:                 strings.TrimSpace(a.formUA),
		referer:            strings.TrimSpace(a.formReferer),
		headers:            strings.TrimSpace(a.formHeaders),
		proxyChoice:        strings.TrimSpace(a.formProxyChoice),
		autoRefresh:        a.formAutoRefresh,
		refreshMins:        a.formRefreshMins,
		noPreview:          a.formNoPreview,
		autoRefreshPreview: a.formAutoRefreshPreview,
		hideDelay:          a.formHideDelay,
		hideBuiltinLogo:    a.formHideBuiltinLogo,
		hideGroup:          a.formHideGroup,
		fetchWithHeaders:   a.formFetchWithHeaders,
		mergeSelectedIDs:   strings.Join(a.mergeSelectedIDs, "\x00"),
	}
}

func (a *app) recordAddConfigDeepLinkBaseline() {
	if a == nil || !a.addModalOpen {
		return
	}
	addConfigDeepLinkBaselines.Store(a, addConfigDeepLinkBaseline{
		gen:  a.addModalGen,
		snap: a.currentAddConfigDraftSnapshot(),
	})
}

// editConfigFormDraftSnapshot captures every editable field of the Edit Config
// form, so an incoming deep link can tell an untouched form from one the user has
// already edited (including the boolean 更新与显示 switches).
type editConfigFormDraftSnapshot struct {
	cfgID              string
	title              string
	url                string
	ua                 string
	referer            string
	headers            string
	username           string
	password           string
	epgURL             string
	proxyID            string
	refreshMins        float64
	autoRefresh        bool
	autoRefreshPreview bool
	noPreview          bool
	hideDelay          bool
	hideBuiltinLogo    bool
	hideGroup          bool
	fetchWithHeaders   bool
	mergeSelectedIDs   string
}

type editConfigFormBaseline struct {
	gen  uint64
	snap editConfigFormDraftSnapshot
}

var editConfigFormBaselines sync.Map // *app -> editConfigFormBaseline

func (a *app) currentEditConfigDraftSnapshot() editConfigFormDraftSnapshot {
	return editConfigFormDraftSnapshot{
		cfgID:              strings.TrimSpace(a.editCfgID),
		title:              strings.TrimSpace(a.editCfgTitle),
		url:                strings.TrimSpace(a.editCfgURL),
		ua:                 strings.TrimSpace(a.editCfgUA),
		referer:            strings.TrimSpace(a.editCfgReferer),
		headers:            strings.TrimSpace(a.editCfgHeaders),
		username:           strings.TrimSpace(a.editCfgUsername),
		password:           strings.TrimSpace(a.editCfgPassword),
		epgURL:             strings.TrimSpace(a.editCfgEPGURL),
		proxyID:            strings.TrimSpace(a.editCfgProxyID),
		refreshMins:        a.editCfgRefreshMins,
		autoRefresh:        a.editCfgAutoRefresh,
		autoRefreshPreview: a.editCfgAutoRefreshPreview,
		noPreview:          a.editCfgNoPreview,
		hideDelay:          a.editCfgHideDelay,
		hideBuiltinLogo:    a.editCfgHideBuiltinLogo,
		hideGroup:          a.editCfgHideGroup,
		fetchWithHeaders:   a.editCfgFetchWithHeaders,
		mergeSelectedIDs:   strings.Join(a.editCfgMergeSelectedIDs, "\x00"),
	}
}

// recordEditConfigBaseline snapshots the freshly loaded Edit Config form so
// hasUnsavedEditConfigDraft can detect real user edits.
func (a *app) recordEditConfigBaseline() {
	if a == nil || !a.editCfgModalOpen {
		return
	}
	editConfigFormBaselines.Store(a, editConfigFormBaseline{
		gen:  a.addModalGen,
		snap: a.currentEditConfigDraftSnapshot(),
	})
}

// hasUnsavedEditConfigDraft reports whether the open Edit Config modal holds
// user edits that an incoming deep link must not discard. An untouched form (and
// a save in flight, which retire-modal-state already handles) returns false.
func (a *app) hasUnsavedEditConfigDraft() bool {
	if a == nil || !a.editCfgModalOpen {
		return false
	}
	cur := a.currentEditConfigDraftSnapshot()
	if v, ok := editConfigFormBaselines.Load(a); ok {
		base := v.(editConfigFormBaseline)
		if base.gen == a.addModalGen {
			return cur != base.snap
		}
	}
	return false
}

// hasUnsavedAddConfigDraft reports whether the open Add Config modal holds an
// in-flight submit or user-entered draft fields that an incoming subscription
// deep link must not silently clobber. An untouched deep-link prefill returns
// false so a subsequent deep link can still replace it.
func (a *app) hasUnsavedAddConfigDraft() bool {
	if a == nil || !a.addModalOpen {
		return false
	}
	if a.addModalBusy {
		return true
	}
	cur := a.currentAddConfigDraftSnapshot()
	if v, ok := addConfigDeepLinkBaselines.Load(a); ok {
		base := v.(addConfigDeepLinkBaseline)
		if base.gen == a.addModalGen {
			return cur != base.snap
		}
	}
	return cur.title != "" ||
		cur.url != "" ||
		cur.pasteText != "" ||
		cur.username != "" ||
		cur.password != "" ||
		cur.mac != "" ||
		cur.epgURL != "" ||
		cur.ua != "" ||
		cur.referer != "" ||
		cur.headers != "" ||
		cur.proxyChoice != "" ||
		cur.mergeSelectedIDs != "" ||
		// The 更新与显示 switches are part of the saved config. A deep link that
		// only carries a URL would otherwise reset a manual toggle (auto refresh,
		// refresh interval, preview/delay/builtin-logo/group visibility) without
		// the user editing any text field.
		!cur.autoRefresh ||
		cur.refreshMins != model.DefaultRefreshIntervalMinutes ||
		cur.noPreview != (cur.tab == 5) ||
		cur.autoRefreshPreview ||
		cur.hideDelay ||
		cur.hideBuiltinLogo ||
		cur.hideGroup ||
		cur.fetchWithHeaders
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
	a.addModalOpen = true
	a.editCfgModalOpen = false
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

func (a *app) openAddChannelModal(cfgID string) {
	a.openAddChannelModalTab(cfgID, 0)
}

func (a *app) openAddChannelModalTab(cfgID string, tab int) {
	defer a.publishUI(changeModal)
	defer a.bumpChannelFormRev()
	a.channelModalGen++
	// Reopening drops a write still in flight for the previous target so this form never
	// renders disabled behind it (BUG-025).
	a.clearModalWrites(modalWriteAddChannel)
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

// Edit Config saving ownership (BUG-020): the form's save-in-flight state is bound to the
// form generation that started it. A save that outlives its modal must never freeze the next
// Edit Config form the user opens, so ownership lives here keyed by *app and a.addModalGen
// instead of in the bare a.editCfgSaving flag alone.
var (
	editConfigSavingMu sync.Mutex
	editConfigSavings  = map[*app]editConfigSavingState{}
)

type editConfigSavingState struct {
	active bool   // a save currently owns the form; gen alone cannot say so, it may be 0
	gen    uint64 // the a.addModalGen the save belongs to
	id     string // config ID being saved, so two saves of the same row cannot overlap
}

// beginEditConfigSave claims the saving slot for the open Edit Config form. It reports false
// when a save is already writing this very config, which keeps 保存修改 from writing the same
// merge row twice from one click plus one keystroke.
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

// releaseEditConfigSave frees the slot for the sequence that owns it, so a save superseded by
// a reopen (or by another config's edit) cannot clear the newer form's saving state.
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

// editConfigSaveOwnedBy reports whether the current generation still has a save in flight.
func (a *app) editConfigSaveOwnedBy(gen uint64) bool {
	if a.modalWriteInFlight(modalWriteEditConfig, gen) {
		return true
	}
	editConfigSavingMu.Lock()
	defer editConfigSavingMu.Unlock()
	cur, ok := editConfigSavings[a]
	return ok && cur.active && cur.gen == gen
}

// clearEditConfigSaving drops any saving ownership when the form is closed or reopened, so a
// save that is still writing never leaves the freshly opened form disabled.
func (a *app) clearEditConfigSaving() {
	editConfigSavingMu.Lock()
	delete(editConfigSavings, a)
	a.editCfgSaving = false
	editConfigSavingMu.Unlock()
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

func (a *app) clearEditChannelModalGen() {
	editChModalGenMu.Lock()
	delete(editChModalGens, a)
	editChModalGenMu.Unlock()
}

// Modal store writes (BUG-025): the three channel/config editors offload their SQLite
// read-clone-mutate-marshal-CAS pipeline to a worker goroutine. Their in-flight state is
// bound to the form generation that started it, exactly like BUG-020's merge save, so a
// save that outlives its modal can neither freeze nor close the form the user reopened for
// another target, and a second click on the same target is refused instead of writing twice.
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
	gen uint64
	// id names the config row an Edit Config write is committing, so a
	// background Stalker session refresh can tell whether the config it read
	// is still owned by a write whose result has not reached live memory yet.
	id   string
	stop func() bool
}

var (
	modalWritesMu sync.Mutex
	modalWrites   = map[modalWriteKey]*modalWriteState{}
)

// beginModalWrite reserves the whole form until its completion is applied. Changing an
// input while a write is in flight must not admit another submit for the same generation.
func (a *app) beginModalWrite(slot modalWriteSlot, gen uint64) bool {
	key := modalWriteKey{app: a, slot: slot}
	modalWritesMu.Lock()
	defer modalWritesMu.Unlock()
	if modalWrites[key] != nil {
		return false
	}
	state := &modalWriteState{gen: gen}
	modalWrites[key] = state
	// The UI dispatcher may drop a completion during shutdown.
	state.stop = context.AfterFunc(a.baseContext(), func() {
		modalWritesMu.Lock()
		if modalWrites[key] == state {
			delete(modalWrites, key)
		}
		modalWritesMu.Unlock()
	})
	return true
}

// endModalWrite releases only the generation that started the write.
func (a *app) endModalWrite(slot modalWriteSlot, gen uint64) {
	key := modalWriteKey{app: a, slot: slot}
	modalWritesMu.Lock()
	if state := modalWrites[key]; state != nil && state.gen == gen {
		delete(modalWrites, key)
		state.stop()
	}
	modalWritesMu.Unlock()
}

// beginModalWriteForConfig is beginModalWrite for an Edit Config save that
// commits one config row; it records which row the write owns.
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

// editConfigSaveInFlightFor reports whether an Edit Config save for id is
// still in flight. It covers the form's save slot and the asynchronous
// Stalker connection worker, whose SQLite row is committed before its
// completion applies the row to live memory. While it holds, live memory for
// id is stale by design and must not be written back to the store.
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
	// An untargeted edit-config write is treated as owning every row, and a
	// targeted one only its own.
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

// modalStoreRestoreRefusal publishes an explicit worker refusal caused by a
// backup restore. The draft form stays open with the standard message and the
// shared refusal notice is queued; the worker carries this flag because a
// failed import clears storeRestorePending without advancing the epoch, so the
// callback cannot infer a refusal from the epoch alone.
func (a *app) modalStoreRestoreRefusal(lang string, formErr *string, formCurrent bool) {
	if formCurrent && formErr != nil {
		*formErr = i18n.T(lang, "正在导入...")
	}
	a.noticeChannelStoreWriteRefusal(errStoreRestorePending)
}

// saveFavoriteCheckedAsync captures the favorite edit on the UI
// thread and persists with the store's checked merge off the UI thread (BUG-025).
func (a *app) saveFavoriteCheckedAsync(origKey string, expected, updated model.Favorite, editGen uint64) {
	lang := a.settings.language
	st := a.store
	epoch := a.storeEpoch.Load()
	beforeWrite := a.testBeforeStoreWrite
	var destExpected *model.Favorite
	if updated.Key != "" && updated.Key != expected.Key {
		destExpected = a.favoriteEditDestinationSnapshot(updated.Key)
	}
	a.editChError = ""
	if !a.beginModalWrite(modalWriteEditChannel, editGen) {
		return
	}
	if !a.beginStoreWrite() {
		a.endModalWrite(modalWriteEditChannel, editGen)
		a.editChError = i18n.T(lang, "应用正在退出")
		return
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
			_, err = st.MergeOrUpdateFavoriteChecked(origKey, expected, updated, destExpected)
			if err == nil {
				preserveRenamedChannelCalibration(st, "", expected.Channel, updated.Channel)
			}
		}()
		a.dispatchUI(changeModal|changeCatalog|changeNotices, func() {
			a.endModalWrite(modalWriteEditChannel, editGen)
			formCurrent := a.editChModalOpen && a.editChOrigKey == origKey &&
				a.editChannelModalGen() == editGen
			if restoreRefused {
				a.modalStoreRestoreRefusal(lang, &a.editChError, formCurrent)
				return
			}
			if a.storeEpoch.Load() != epoch || a.storeRestorePending.Load() {
				return
			}
			if err == nil {
				a.preserveRenamedChannelASR("", expected.Channel, updated.Channel)
				a.preserveRenamedChannelAudioTrack("", expected.Channel, updated.Channel)
				a.applyPlayerChannelEPGEdit("", expected.Channel, updated.Channel)
			}
			if !formCurrent {
				// A late favorite edit still lands in the list, but must never touch a form the
				// user already reopened for another row.
				if err == nil {
					_ = a.reloadFavoritesFromStore()
				}
				return
			}
			if err != nil {
				_ = a.reloadFavoritesFromStore()
				switch {
				case errors.Is(err, store.ErrFavoriteNotFound):
					a.editChError = i18n.T(lang, "目标收藏频道不存在或已被取消收藏")
				case errors.Is(err, store.ErrFavoriteConflict):
					a.editChError = i18n.T(lang, "保存失败：") + store.ErrFavoriteConflict.Error()
				default:
					a.editChError = i18n.T(lang, "保存失败：") + err.Error()
				}
				return
			}
			_ = a.reloadFavoritesFromStore()
			a.favSelectedID = updated.Key
			a.editChModalOpen = false
			a.clearFavoriteEditSnapshot()
			prefix := i18n.T(lang, "已更新收藏频道「")
			a.setNotice(prefix+updated.Channel.Name()+playerClosingQuote(prefix), false)
		})
	}()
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
	// Reopening the editor drops any write still in flight for the previous target: the new
	// form must never render disabled behind a save the user already walked away from
	// (BUG-025, mirroring BUG-020's form-generation ownership).
	a.clearModalWrites(modalWriteEditChannel)
	a.editChModalOpen = true
	a.editChIsFav = isFav
	a.editChCfgID = cfgID
	a.editChConfigRev = a.configRevs[cfgID]
	a.editChEntryID = ch.EntryID()
	a.editChOrigKey = ch.Key()
	if isFav {
		a.editChOrigKey = itemSelectionID(ch, true)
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
	a.editChTvgShift = ch[model.KeyTvgShift]
	a.editChLogo = ch[model.KeyTvgLogo]
	a.editChUA = ch[model.KeyHTTPUserAgent]
	a.editChReferer = ch[model.KeyHTTPReferrer]
	a.editChHeaders = ch[model.KeyHTTPHeader]
	a.editChCatchup = ch[model.KeyCatchup]
	a.editChCatchupSource = ch[model.KeyCatchupSource]
	a.editChHTTPProxy = ch[model.KeyHTTPProxy]
	a.editChSOCKS5Proxy = ch[model.KeySOCKS5Proxy]
	a.editChIsFusion = channelEditFusionActive(ch)
	a.editChFusionVideo = ch[model.KeyFusionVideo]
	if a.editChIsFusion && strings.TrimSpace(a.editChFusionVideo) == "" {
		a.editChFusionVideo = ch.URL()
	}
	a.editChFusionAudio = ch[model.KeyFusionAudio]
	a.editChVideoDelay = ch[model.KeyVideoDelay]
	a.editChAudioDelay = ch[model.KeyAudioDelay]
	a.editChError = ""
}

// A9 retired modal projection. The canonical modal state (which sheet is open,
// the add/edit form drafts, LAN queue, share link, confirmations) lives on
// *app; each mounted window keeps the window-local signals here that widgets
// bind to. An edit commits in the widget's OnChange; a programmatic change
// publishes changeModal and projectModalSignals re-seeds the signals, while a
// form reset also bumps the window's configFormRev/channelFormRev/shareRev so
// an open sheet starts clean.
type modalFormSignals struct {
	cfgMode *ui.Signal[int] // 0 none, 1 add config, 2 edit config
	cfgTab  *ui.Signal[int]
	cfgType *ui.Signal[model.ConfigType]

	title, url, pasteText, username, password, mac, epgURL *ui.Signal[string]
	ua, referer, headers, proxyChoice                      *ui.Signal[string]
	refreshMins                                            *ui.Signal[float64]
	autoRefresh, noPreview, autoRefreshPreview             *ui.Signal[bool]
	autoPreviewView, hideDelay, hideBuiltinLogo, hideGroup *ui.Signal[bool]
	fetchWithHeaders, advancedOpen                         *ui.Signal[bool]

	mergeSelected *ui.Signal[[]string]
	mergeQuery    *ui.Signal[string]
	mergeItems    *ui.Signal[[]mergeSourceItem]
	mergeView     *ui.Memo[[]mergeSourceItem]

	cfgError                               *ui.Signal[string]
	cfgBusy, cfgRefreshBusy, cfgCanRefresh *ui.Signal[bool]

	chMode                                                 *ui.Signal[int] // 0 none, 1 add channel, 2 edit channel
	chTab                                                  *ui.Signal[int]
	chURL, chName, chGroup, chTvgID, chTvgName, chTvgShift *ui.Signal[string]
	chLogo, chUA, chReferer, chHeaders                     *ui.Signal[string]
	chCatchup, chCatchupSource, chHTTPProxy, chSOCKS5Proxy *ui.Signal[string]
	chBatchText, chFusVideo, chFusAudio                    *ui.Signal[string]
	fusVDelay, fusADelay                                   *ui.Signal[float64]
	chVDelay, chADelay                                     *ui.Signal[string]
	chFusion, chEditIsFav                                  *ui.Signal[bool]
	chError                                                *ui.Signal[string]
	chBusy                                                 *ui.Signal[bool]
	favorites                                              *ui.Signal[[]model.Favorite]
	favAdded                                               *ui.Set[string]
	chGen                                                  uint64

	probeChecking *ui.Signal[bool]
	probeKind     *ui.Signal[source.SniffOutcomeKind]
	probeDetail   *ui.Signal[string]
	probeURL      *ui.Signal[string]
	detKind       *ui.Signal[source.URLKind]

	configWindowPresent *ui.Signal[bool]
	guideTitle          *ui.Signal[string]

	deleteOpen  *ui.Signal[bool]
	deleteTitle *ui.Signal[string]
	dupOpen     *ui.Signal[bool]
	dupTitle    *ui.Signal[string]

	lanURL, lanStatus, lanError *ui.Signal[string]
	lanConfirmBusy              *ui.Signal[bool]
	lanPending                  *ui.Signal[bool]
	lanPendingTitle             *ui.Signal[string]
	lanPendingCount             *ui.Signal[int]
	lanPendingQueueLen          *ui.Signal[int]
}

// mergeSourceItem is one projected candidate of the config merge picker.
type mergeSourceItem struct {
	id    string
	label string
	count int
}

func newModalFormSignals() *modalFormSignals {
	f := &modalFormSignals{
		cfgMode:             ui.NewSignal(0),
		cfgTab:              ui.NewSignal(0),
		cfgType:             ui.NewSignal(model.ConfigTypeRemote),
		title:               ui.NewSignal(""),
		url:                 ui.NewSignal(""),
		pasteText:           ui.NewSignal(""),
		username:            ui.NewSignal(""),
		password:            ui.NewSignal(""),
		mac:                 ui.NewSignal(""),
		epgURL:              ui.NewSignal(""),
		ua:                  ui.NewSignal(""),
		referer:             ui.NewSignal(""),
		headers:             ui.NewSignal(""),
		proxyChoice:         ui.NewSignal(""),
		refreshMins:         ui.NewSignal(float64(model.DefaultRefreshIntervalMinutes)),
		autoRefresh:         ui.NewSignal(true),
		noPreview:           ui.NewSignal(false),
		autoRefreshPreview:  ui.NewSignal(false),
		autoPreviewView:     ui.NewSignal(false),
		hideDelay:           ui.NewSignal(false),
		hideBuiltinLogo:     ui.NewSignal(false),
		hideGroup:           ui.NewSignal(false),
		fetchWithHeaders:    ui.NewSignal(false),
		advancedOpen:        ui.NewSignal(false),
		mergeSelected:       ui.NewSignalFunc([]string(nil), slices.Equal),
		mergeQuery:          ui.NewSignal(""),
		mergeItems:          ui.NewSignalFunc([]mergeSourceItem(nil), mergeSourceItemsEqual),
		cfgError:            ui.NewSignal(""),
		cfgBusy:             ui.NewSignal(false),
		cfgRefreshBusy:      ui.NewSignal(false),
		cfgCanRefresh:       ui.NewSignal(false),
		chMode:              ui.NewSignal(0),
		chTab:               ui.NewSignal(0),
		chURL:               ui.NewSignal(""),
		chName:              ui.NewSignal(""),
		chGroup:             ui.NewSignal(""),
		chTvgID:             ui.NewSignal(""),
		chTvgName:           ui.NewSignal(""),
		chTvgShift:          ui.NewSignal(""),
		chLogo:              ui.NewSignal(""),
		chUA:                ui.NewSignal(""),
		chReferer:           ui.NewSignal(""),
		chHeaders:           ui.NewSignal(""),
		chCatchup:           ui.NewSignal(""),
		chCatchupSource:     ui.NewSignal(""),
		chHTTPProxy:         ui.NewSignal(""),
		chSOCKS5Proxy:       ui.NewSignal(""),
		chBatchText:         ui.NewSignal(""),
		chFusVideo:          ui.NewSignal(""),
		chFusAudio:          ui.NewSignal(""),
		fusVDelay:           ui.NewSignal(float64(0)),
		fusADelay:           ui.NewSignal(float64(0)),
		chVDelay:            ui.NewSignal(""),
		chADelay:            ui.NewSignal(""),
		chFusion:            ui.NewSignal(false),
		chEditIsFav:         ui.NewSignal(false),
		chError:             ui.NewSignal(""),
		chBusy:              ui.NewSignal(false),
		favorites:           ui.NewSignalFunc([]model.Favorite(nil), favoritesLookEqual),
		favAdded:            ui.NewSet[string](),
		probeChecking:       ui.NewSignal(false),
		probeKind:           ui.NewSignal(source.SniffOutcomeKind("")),
		probeDetail:         ui.NewSignal(""),
		probeURL:            ui.NewSignal(""),
		detKind:             ui.NewSignal(source.URLKindRemote),
		configWindowPresent: ui.NewSignal(false),
		guideTitle:          ui.NewSignal(""),
		deleteOpen:          ui.NewSignal(false),
		deleteTitle:         ui.NewSignal(""),
		dupOpen:             ui.NewSignal(false),
		dupTitle:            ui.NewSignal(""),
		lanURL:              ui.NewSignal(""),
		lanStatus:           ui.NewSignal(""),
		lanError:            ui.NewSignal(""),
		lanConfirmBusy:      ui.NewSignal(false),
		lanPending:          ui.NewSignal(false),
		lanPendingTitle:     ui.NewSignal(""),
		lanPendingCount:     ui.NewSignal(0),
		lanPendingQueueLen:  ui.NewSignal(0),
	}
	f.mergeView = ui.NewMemoFunc(func() []mergeSourceItem {
		items := f.mergeItems.Get()
		selected := f.mergeSelected.Get()
		query := strings.ToLower(strings.TrimSpace(f.mergeQuery.Get()))
		rank := func(id string) int {
			if i := slices.Index(selected, id); i >= 0 {
				return i
			}
			return len(selected)
		}
		out := make([]mergeSourceItem, 0, len(items))
		for _, it := range items {
			if query != "" && !strings.Contains(strings.ToLower(it.label), query) {
				continue
			}
			out = append(out, it)
		}
		slices.SortStableFunc(out, func(x, y mergeSourceItem) int { return rank(x.id) - rank(y.id) })
		return out
	}, nil)
	return f
}

func mergeSourceItemsEqual(a, b []mergeSourceItem) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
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

func ensureBoolSignal(p **ui.Signal[bool]) {
	if *p == nil {
		*p = ui.NewSignal(false)
	}
}

func ensureRevSignal(p **ui.Signal[uint64]) {
	if *p == nil {
		*p = ui.NewSignal[uint64](0)
	}
}

// ensureModalSignals allocates the A9-owned modal open flags and form revision
// signals on first mount. A3's mountChannelModals allocates its own flags.
func (a *app) ensureModalSignals(w *windowSignals) {
	if w == nil {
		return
	}
	m := &w.modal
	ensureBoolSignal(&m.addConfigOpen)
	ensureBoolSignal(&m.editConfigOpen)
	ensureBoolSignal(&m.guideOpen)
	ensureBoolSignal(&m.shareOpen)
	ensureBoolSignal(&m.deepLinkConfirmOpen)
	ensureBoolSignal(&m.addChannelOpen)
	ensureBoolSignal(&m.editChannelOpen)
	ensureBoolSignal(&m.lanOpen)
	ensureRevSignal(&m.configFormRev)
	ensureRevSignal(&m.channelFormRev)
	ensureRevSignal(&m.shareRev)
	ensureRevSignal(&m.lanRev)
	// The config window's proxy picker reads the named-proxy list reactively;
	// projectModalSignals keeps this signal in step with the app on every
	// changeSettings/changeModal tick (the Settings window seeds its own).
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

	f.configWindowPresent.Set(a.hasConfigFormWindow())
	f.guideTitle.Set(a.guideModalTitle)

	cfgMode := 0
	switch {
	case a.addModalOpen:
		cfgMode = 1
	case a.editCfgModalOpen:
		cfgMode = 2
	}
	f.cfgMode.Set(cfgMode)
	f.cfgTab.Set(a.addTabIndex)
	f.mergeQuery.Set(a.mergeSearchQuery)
	if cfgMode == 2 {
		a.editCfgProxyID = a.resolveNamedProxyChoice(a.editCfgProxyID)
		f.cfgType.Set(a.editCfgType)
		f.title.Set(a.editCfgTitle)
		f.url.Set(a.editCfgURL)
		f.username.Set(a.editCfgUsername)
		f.password.Set(a.editCfgPassword)
		f.mac.Set(a.editCfgPassword)
		f.epgURL.Set(a.editCfgEPGURL)
		f.ua.Set(a.editCfgUA)
		f.referer.Set(a.editCfgReferer)
		f.headers.Set(a.editCfgHeaders)
		f.proxyChoice.Set(a.editCfgProxyID)
		f.refreshMins.Set(a.editCfgRefreshMins)
		f.autoRefresh.Set(a.editCfgAutoRefresh)
		f.noPreview.Set(a.editCfgNoPreview)
		f.autoRefreshPreview.Set(a.editCfgAutoRefreshPreview)
		f.autoPreviewView.Set(a.editCfgAutoRefreshPreview && !a.editCfgNoPreview)
		f.hideDelay.Set(a.editCfgHideDelay)
		f.hideBuiltinLogo.Set(a.editCfgHideBuiltinLogo)
		f.hideGroup.Set(a.editCfgHideGroup)
		f.fetchWithHeaders.Set(a.editCfgFetchWithHeaders)
		f.advancedOpen.Set(a.editCfgAdvancedOpen)
		a.editCfgMergeSelectedIDs = a.pruneMergeSelection(a.editCfgMergeSelectedIDs, a.editCfgID)
		f.mergeSelected.Set(slices.Clone(a.editCfgMergeSelectedIDs))
		f.cfgError.Set(a.editCfgError)
		f.cfgBusy.Set(a.editConfigSaveOwnedBy(a.addModalGen))
		f.cfgRefreshBusy.Set(a.busyMessage != "")
		f.cfgCanRefresh.Set(a.editConfigCanRefresh())
	} else {
		a.formProxyChoice = a.resolveNamedProxyChoice(a.formProxyChoice)
		f.cfgType.Set(model.ConfigTypeRemote)
		f.title.Set(a.formTitle)
		f.url.Set(a.formURL)
		f.pasteText.Set(a.formPasteText)
		f.username.Set(a.formUsername)
		f.password.Set(a.formPassword)
		f.mac.Set(a.formMAC)
		f.epgURL.Set(a.formEPGURL)
		f.ua.Set(a.formUA)
		f.referer.Set(a.formReferer)
		f.headers.Set(a.formHeaders)
		f.proxyChoice.Set(a.formProxyChoice)
		f.refreshMins.Set(a.formRefreshMins)
		f.autoRefresh.Set(a.formAutoRefresh)
		f.noPreview.Set(a.formNoPreview)
		f.autoRefreshPreview.Set(a.formAutoRefreshPreview)
		f.autoPreviewView.Set(a.formAutoRefreshPreview && !a.formNoPreview)
		f.hideDelay.Set(a.formHideDelay)
		f.hideBuiltinLogo.Set(a.formHideBuiltinLogo)
		f.hideGroup.Set(a.formHideGroup)
		f.fetchWithHeaders.Set(a.formFetchWithHeaders)
		f.advancedOpen.Set(a.formAdvancedOpen)
		a.mergeSelectedIDs = a.pruneMergeSelection(a.mergeSelectedIDs, "")
		f.mergeSelected.Set(slices.Clone(a.mergeSelectedIDs))
		f.cfgError.Set(a.formError)
		f.cfgBusy.Set(a.addModalBusy)
		f.cfgRefreshBusy.Set(false)
		f.cfgCanRefresh.Set(false)
	}
	var merge *model.Config
	if cfgMode == 2 {
		merge = a.findConfigByID(a.editCfgID)
	}
	items := make([]mergeSourceItem, 0, len(a.configs))
	for _, cfg := range a.configs {
		if !mergeSourceAvailableForEdit(cfg, merge) {
			continue
		}
		items = append(items, mergeSourceItem{id: cfg.ID, label: cfg.DisplayTitle(), count: cfg.ChannelCount})
	}
	f.mergeItems.Set(items)

	chMode := 0
	switch {
	case a.channelModalOpen:
		chMode = 1
	case a.editChModalOpen:
		chMode = 2
	}
	f.chMode.Set(chMode)
	f.chTab.Set(a.channelModalTab)
	if chMode == 2 {
		f.chName.Set(a.editChName)
		f.chURL.Set(a.editChURL)
		f.chGroup.Set(a.editChGroup)
		f.chTvgID.Set(a.editChTvgID)
		f.chTvgName.Set(a.editChTvgName)
		f.chTvgShift.Set(a.editChTvgShift)
		f.chLogo.Set(a.editChLogo)
		f.chUA.Set(a.editChUA)
		f.chReferer.Set(a.editChReferer)
		f.chHeaders.Set(a.editChHeaders)
		f.chCatchup.Set(a.editChCatchup)
		f.chCatchupSource.Set(a.editChCatchupSource)
		f.chHTTPProxy.Set(a.editChHTTPProxy)
		f.chSOCKS5Proxy.Set(a.editChSOCKS5Proxy)
		f.chVDelay.Set(a.editChVideoDelay)
		f.chADelay.Set(a.editChAudioDelay)
		f.chFusion.Set(a.editChIsFusion)
		// Seed the fusion stream fields too; without them the Edit sheet's Video &
		// Audio URL inputs rendered blank/stale until the user retyped them.
		f.chFusVideo.Set(a.editChFusionVideo)
		f.chFusAudio.Set(a.editChFusionAudio)
		f.chEditIsFav.Set(a.editChIsFav)
		f.chError.Set(a.editChError)
		f.chBusy.Set(a.editChannelModalWriteInFlight())
	} else {
		f.chName.Set(a.chFormName)
		f.chURL.Set(a.chFormURL)
		f.chGroup.Set(a.chFormGroup)
		f.chTvgID.Set(a.chFormTvgID)
		f.chTvgName.Set(a.chFormTvgName)
		f.chTvgShift.Set("")
		f.chLogo.Set(a.chFormLogo)
		f.chUA.Set(a.chFormUA)
		f.chReferer.Set(a.chFormReferer)
		f.chHeaders.Set(a.chFormHeaders)
		f.chCatchup.Set(a.chFormCatchup)
		f.chCatchupSource.Set(a.chFormCatchupSource)
		f.chHTTPProxy.Set(a.chFormHTTPProxy)
		f.chSOCKS5Proxy.Set(a.chFormSOCKS5Proxy)
		f.chBatchText.Set(a.chFormBatchText)
		f.chFusVideo.Set(a.chFusionVideoURL)
		f.chFusAudio.Set(a.chFusionAudioURL)
		f.fusVDelay.Set(a.chFusionVideoDelay)
		f.fusADelay.Set(a.chFusionAudioDelay)
		f.chVDelay.Set("")
		f.chADelay.Set("")
		f.chFusion.Set(false)
		f.chEditIsFav.Set(false)
		f.chError.Set(a.channelFormError)
		f.chBusy.Set(a.channelModalBusy || a.addChannelModalWriteInFlight())
	}
	if f.chGen != a.channelModalGen {
		f.chGen = a.channelModalGen
		f.favAdded.Clear()
	}
	favs := make([]model.Favorite, len(a.favorites))
	copy(favs, a.favorites)
	f.favorites.Set(favs)

	probe := a.addLinkProbeView()
	f.probeChecking.Set(probe.checking)
	f.probeKind.Set(probe.kind)
	f.probeDetail.Set(probe.detail)
	f.probeURL.Set(probe.url)
	f.detKind.Set(source.DetectURL(a.formURL).Kind)

	f.deleteOpen.Set(a.deleteConfirmOpen)
	f.deleteTitle.Set(a.deleteConfirmCfgTitle)
	prompt := a.duplicateConfigPromptForApp()
	prompt.mu.Lock()
	f.dupOpen.Set(prompt.open)
	f.dupTitle.Set(prompt.title)
	prompt.mu.Unlock()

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

// mountModals mounts A9's retained sheets plus the A3 channel sheets, A8 scan
// sheet and A9 share sheet for the main window.
func (a *app) mountModals(w *windowSignals) {
	if w == nil {
		return
	}
	applyAPTVTheme(w, false)
	a.ensureModalSignals(w)
	f := newModalFormSignals()
	revs := &modalRevSet{config: w.modal.configFormRev, channel: w.modal.channelFormRev, share: w.modal.shareRev}
	a.registerModalRevs(revs)
	ui.OnCleanup(func() { a.unregisterModalRevs(revs) })
	a.watchModalSignals(w, f)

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

// standaloneModalWindow mounts one A9 sheet for a view that has no main mount,
// such as a focused UI test or an auxiliary window.
func (a *app) standaloneModalWindow(mount func(*windowSignals, *modalFormSignals)) {
	a.mountWindowUI(windowMain, func(w *windowSignals) {
		applyAPTVTheme(w, false)
		a.ensureModalSignals(w)
		f := newModalFormSignals()
		revs := &modalRevSet{config: w.modal.configFormRev, channel: w.modal.channelFormRev, share: w.modal.shareRev}
		a.registerModalRevs(revs)
		ui.OnCleanup(func() { a.unregisterModalRevs(revs) })
		a.watchModalSignals(w, f)
		mount(w, f)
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

					headerKey := "自定义请求头 (每行 Key: Value)"
					invalidHeaders := func() bool { return f.cfgError.Get() == i18n.TForLang(w.appearance.resolvedLang.Get(), headerKey) }
					ui.Field(t("自定义 Header"), func() {
						lobeTextArea(f.headers, tr("每行一条 Name: Value 或 Name=Value"), 2, 4, disabled, invalidHeaders).
							OnChange(func() {
								a.cfgSetString(f, f.headers, &a.formHeaders, &a.editCfgHeaders)
								if !edit {
									a.invalidateAddLinkProbe()
									a.publishUI(changeModal)
								}
							})
					}).Error(func() string {
						if invalidHeaders() {
							return i18n.TForLang(w.appearance.resolvedLang.Get(), headerKey)
						}
						return ""
					})

					epgKey := "专属 EPG 地址必须为有效的 http:// 或 https:// 地址"
					invalidEPG := func() bool { return f.cfgError.Get() == i18n.TForLang(w.appearance.resolvedLang.Get(), epgKey) }
					ui.Field(t("专属 EPG 地址"), func() {
						lobeInput(f.epgURL, tr("可选，优先于全局 EPG"), disabled, invalidEPG).
							OnChange(func() { a.cfgSetString(f, f.epgURL, &a.formEPGURL, &a.editCfgEPGURL) })
					}).Error(func() string {
						if invalidEPG() {
							return i18n.TForLang(w.appearance.resolvedLang.Get(), epgKey)
						}
						return ""
					})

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
	a.ensureModalSignals(w)
	f := newModalFormSignals()
	revs := &modalRevSet{config: w.modal.configFormRev, channel: w.modal.channelFormRev, share: w.modal.shareRev}
	a.registerModalRevs(revs)
	ui.OnCleanup(func() { a.unregisterModalRevs(revs) })
	a.watchModalSignals(w, f)
	a.mountToastFor(w)
	ui.Current().Root().Style(theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgLayout) }))
	// Keyed on the resolved language: under 跟随系统 the stored setting does not
	// change when the OS locale does, but this tree's labels must.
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

func (a *app) mountAddConfigFallback(w *windowSignals, f *modalFormSignals) {
	ui.Show(func() bool { return !f.configWindowPresent.Get() }, func() {
		lobeModalKeyed("modal-add-cfg", w.modal.addConfigOpen, func() {
			a.closeAddConfigModal()
		}, func() {
			ui.Shortcut(ui.Cmd, ui.KeyEnter, a.submitConfigForm)
			// The panel is rebuilt on a live language (or OS locale) switch so the
			// static field labels follow the resolved language while it is open.
			ui.DynamicOn(func() string { return string(w.appearance.resolvedLang.Get()) }, func(string) {
				ui.Column().Style(a9ClampedWidth(w, 620, 460, 64), s.Gap(10)).Children(func() {
					a.renderAddConfigFormBody(w, f, false)
				})
			})
		})
	})
}

func (a *app) mountEditConfigFallback(w *windowSignals, f *modalFormSignals) {
	ui.Show(func() bool { return !f.configWindowPresent.Get() }, func() {
		lobeModalKeyed("modal-edit-cfg", w.modal.editConfigOpen, func() {
			a.closeEditConfigModal()
		}, func() {
			ui.Shortcut(ui.Cmd, ui.KeyEnter, a.submitConfigForm)
			ui.DynamicOn(func() string { return string(w.appearance.resolvedLang.Get()) }, func(string) {
				ui.Column().Style(a9ClampedWidth(w, 620, 460, 64), s.Gap(10)).Children(func() {
					a.renderEditConfigFormBody(w, f, false)
				})
			})
		})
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

func (a *app) renderAddRemoteForm(w *windowSignals, f *modalFormSignals, inWindow bool) {
	tr := trFunc(w)
	langNow := func(key string) string { return i18n.TForLang(w.appearance.resolvedLang.Peek(), key) }
	t := func(key string) string { return i18n.TForLang(w.appearance.resolvedLang.Peek(), key) }
	urlErrKey := "请输入有效的 http:// 或 https:// 订阅地址"
	urlBad := func() bool { return f.cfgError.Get() == i18n.TForLang(w.appearance.resolvedLang.Get(), urlErrKey) }
	banner := func() string {
		msg := f.cfgError.Get()
		if msg == "" {
			return ""
		}
		if urlBad() || a.cfgErrorShowsAdvanced(w, f) {
			return ""
		}
		return msg
	}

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
			}).Error(func() string {
				if urlBad() {
					return f.cfgError.Get()
				}
				return ""
			})

			ui.Show(func() bool { return f.probeChecking.Get() }, func() {
				ui.Text(tr("正在检测链接...")).Style(s.FontSize(12), a9DescriptionTextStyle(), s.SingleLine(true))
			})
			ui.Show(func() bool { return f.probeKind.Get() == source.SniffOutcomeSingleStream }, func() {
				layout.Block(layout.BlockProps{Variant: layout.BlockFilled}).
					Style(s.Width(s.Fill), s.Padding(8, 10)).Children(func() {
					ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
						ui.Text(tr("该链接是单个直播流，不是订阅播放列表")).Style(s.FontSize(12), a9PrimaryTextStyle(), s.SingleLine(true))
						ui.Show(func() bool { return f.probeDetail.Get() != "" }, func() {
							ui.Text(f.probeDetail).Style(s.FontSize(11), a9DescriptionTextStyle(), s.SingleLine(true))
						})
						ui.Row().Style(s.Width(s.Fill), s.Justify(s.End), s.Gap(8), s.Wrap(true)).Children(func() {
							action.Button(tr("立即播放"), action.ButtonProps{Variant: action.Default, Size: theme.Small}).
								OnClick(a.playSmartSingleStream)
							lobeButton(tr("存为单频道配置"), action.ButtonProps{Variant: action.Primary, Size: theme.Small}, f.cfgBusy.Get).
								OnClick(a.saveSmartSingleStreamConfig)
							lobeButton(tr("继续按订阅添加"), action.ButtonProps{Variant: action.Text, Size: theme.Small}, f.cfgBusy.Get).
								OnClick(a.submitRemoteConfigAsSubscription)
						})
					})
				})
			})
			ui.Show(func() bool { return f.probeKind.Get() == source.SniffOutcomePlaylist }, func() {
				layout.Block(layout.BlockProps{Variant: layout.BlockFilled}).
					Style(s.Width(s.Fill), s.Padding(8, 10)).Children(func() {
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
						ui.Text(tr("检测到订阅播放列表，可直接保存")).Style(s.FontSize(12), a9PrimaryTextStyle(), s.Grow(1))
						ui.Show(func() bool { return f.probeDetail.Get() != "" }, func() {
							ui.Text(f.probeDetail).Style(s.FontSize(11), a9DescriptionTextStyle(), s.SingleLine(true), s.NoShrink(true))
						})
					})
				})
			})

			detectionShown := func(kind source.URLKind) func() bool {
				return func() bool {
					return f.probeURL.Get() == "" && strings.TrimSpace(f.url.Get()) != "" && !f.cfgBusy.Get() && f.detKind.Get() == kind
				}
			}
			convertToXtream := func(kindCopyKey string) {
				ui.Text(tr(kindCopyKey)).Style(s.FontSize(12), a9PrimaryTextStyle(), s.Grow(1))
				action.Button(tr("转换为 Xtream（获取全部频道）"), action.ButtonProps{Variant: action.Default, Size: theme.Small}).
					OnClick(func() { a.convertAddFormToXtream(f.url.Peek()) })
			}
			ui.Show(detectionShown(source.URLKindXtreamList), func() {
				layout.Block(layout.BlockProps{Variant: layout.BlockFilled}).
					Style(s.Width(s.Fill), s.Padding(8, 10)).Children(func() {
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8), s.Wrap(true)).Children(func() {
						convertToXtream("检测到 Xtream Codes 配置")
						lobeButton(tr("仍按订阅添加"), action.ButtonProps{Variant: action.Text, Size: theme.Small}, f.cfgBusy.Get).
							OnClick(a.submitRemoteConfigAsSubscription)
					})
				})
			})
			ui.Show(detectionShown(source.URLKindXtreamChannel), func() {
				layout.Block(layout.BlockProps{Variant: layout.BlockFilled}).
					Style(s.Width(s.Fill), s.Padding(8, 10)).Children(func() {
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8), s.Wrap(true)).Children(func() {
						convertToXtream("检测到 Xtream Codes 频道地址")
						action.Button(tr("不转换"), action.ButtonProps{Variant: action.Text, Size: theme.Small}).
							OnClick(func() {
								a.setAddLinkProbe(modalLinkProbe{url: strings.TrimSpace(a.formURL)})
								a.publishUI(changeModal)
							})
					})
				})
			})
			ui.Show(func() bool {
				return f.probeURL.Get() == "" && strings.TrimSpace(f.url.Get()) != "" && !f.cfgBusy.Get() &&
					f.detKind.Get() == source.URLKindSingleChannel &&
					m3u.IsSupportedStreamURL(strings.TrimSpace(f.url.Get()))
			}, func() {
				layout.Block(layout.BlockProps{Variant: layout.BlockFilled}).
					Style(s.Width(s.Fill), s.Padding(8, 10)).Children(func() {
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
						ui.Text(tr("检测到单频道地址")).Style(s.FontSize(12), a9PrimaryTextStyle(), s.Grow(1))
						action.Button(tr("存为空白配置"), action.ButtonProps{Variant: action.Default, Size: theme.Small}).
							OnClick(func() {
								defer a.publishUI(changeModal | changeNotices)
								if !a.validateAddConfigEPGURL() || !a.validateAddConfigHeaders() {
									return
								}
								det := source.DetectURL(strings.TrimSpace(a.formURL))
								rawStream := strings.TrimSpace(a.formURL)
								if !m3u.IsSupportedStreamURL(rawStream) {
									a.formError = t("请输入有效的直播流地址（请检查协议和端口）")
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
		a.renderAddConfigCancel(w, f)
		lbl := func() string {
			if f.cfgBusy.Get() {
				return i18n.TForLang(w.appearance.resolvedLang.Get(), "正在验证...")
			}
			return i18n.TForLang(w.appearance.resolvedLang.Get(), "保存")
		}
		lobeButton(lbl, action.ButtonProps{Variant: action.Primary}, f.cfgBusy.Get).OnClick(a.submitRemoteConfig)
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
		a.renderAddConfigCancel(w, f)
		lbl := func() string {
			if f.cfgBusy.Get() {
				return i18n.TForLang(w.appearance.resolvedLang.Get(), "正在解析...")
			}
			return i18n.TForLang(w.appearance.resolvedLang.Get(), "导入")
		}
		lobeButton(lbl, action.ButtonProps{Variant: action.Primary}, f.cfgBusy.Get).OnClick(a.submitLocalPasteConfig)
	})
}

func (a *app) submitLocalPasteConfig() {
	defer a.publishUI(changeModal | changeCatalog | changeNotices)
	// A second submit while one is running would import the same pasted list twice
	// (BUG-018): the form's primary button and its Enter shortcut both land here.
	if a.addConfigSubmitBlocked() {
		return
	}
	if validateOptionalEPGURL(a.formEPGURL) != "" || !a.validateAddConfigHeaders() {
		return
	}
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	raw := a.formPasteText
	if strings.TrimSpace(raw) == "" {
		a.formError = tr("请粘贴 M3U/TXT 内容或点击选择本地文件")
		return
	}
	title := a.formTitle
	epgURL := strings.TrimSpace(a.formEPGURL)
	myGen := a.addModalGen
	seq := a.nextConfigSeq()
	// Supersede any standalone link probe and own the form's busy flag for this import.
	epoch := a.storeEpoch.Load()
	submitSeq := a.beginAddConfigSubmit()
	finishSubmit := func() { a.endAddConfigSubmit(submitSeq) }
	a.formError = ""
	a.addModalBusy = true

	go func() {
		cfg, parseErr := source.ImportLocalBytes(title, []byte(raw))
		var prepared *store.PreparedConfigSave
		if parseErr == nil {
			cfg.ID = store.NewID("cfg")
			cfg.EPGURL = epgURL
			cfg.Seq = seq
			cfg.Selected = true
			prepared, parseErr = store.PrepareConfigSaveNormalized(cfg)
		}
		a.dispatchUI(changeModal|changeCatalog|changeNotices, func() {
			if a.addModalGen != myGen || !a.addModalOpen || !a.addSubmitOwnsForm(submitSeq, epoch) {
				return
			}
			if parseErr != nil {
				a.addModalBusy = false
				finishSubmit()
				a.formError = scrubModalErrorCredentials(parseErr.Error())
				return
			}
			a.commitPreparedNewConfigForEpoch(epoch, prepared, nil, a.uiCompletion(changeModal|changeCatalog|changeNotices), func(saved *model.Config) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.closeAddConfigModal()
				}
				finishSubmit()
				a.setNotice(fmt.Sprintf(tr("已导入本地配置「%s」（%d 个频道）"), saved.DisplayTitle(), saved.ChannelCount), false)
			}, func(err error) {
				finishSubmit()
				if a.addModalOpen && a.addModalGen == myGen {
					a.addModalBusy = false
					a.formError = tr("保存失败：") + err.Error()
				}
			})
		})
	}()
}

// The advanced section owns its field errors while expanded. Keep the message
// visible at form level if the user collapses it after a failed submit.
func (a *app) advancedConfigFieldShowsError(message string, expanded bool) bool {
	return expanded && (message == a.locText("专属 EPG 地址必须为有效的 http:// 或 https:// 地址") ||
		message == a.locText("自定义请求头 (每行 Key: Value)"))
}

func (a *app) renderAddBlankForm(w *windowSignals, f *modalFormSignals, inWindow bool) {
	tr := trFunc(w)
	langNow := func(key string) string { return i18n.TForLang(w.appearance.resolvedLang.Peek(), key) }
	titleErrKey := "配置名称不能为空"
	titleBad := func() bool { return f.cfgError.Get() == i18n.TForLang(w.appearance.resolvedLang.Get(), titleErrKey) }
	banner := func() string {
		msg := f.cfgError.Get()
		if msg == "" {
			return ""
		}
		if titleBad() || a.cfgErrorShowsAdvanced(w, f) {
			return ""
		}
		return msg
	}
	a.renderConfigFormShellWithAlert(w, f, "add-blank-scroll", inWindow, banner, func() {
		configFormColumns(func() {
			ui.Field(langNow("配置名称 *"), func() {
				lobeInput(f.title, tr("例如：自建频道"), staticBool(false), titleBad).
					OnChange(func() { a.addSetString(f, f.title, &a.formTitle) })
			}).Error(func() string {
				if titleBad() {
					return f.cfgError.Get()
				}
				return ""
			})
		}, func() {
			a.renderConfigDisplaySwitches(w, f, "add-blk", false, true, true, staticBool(false))
		})
		a.renderConfigAdvancedSection(w, f, "add-blk", f.advancedOpen, false, true, staticBool(false), false)
	}, func() {
		a.renderAddConfigCancel(w, f)
		action.Button(tr("创建"), action.ButtonProps{Variant: action.Primary}).OnClick(a.submitBlankConfig)
	})
}

// submitBlankConfig creates the blank config of the 添加空白配置 form, shared by the
// form's primary button and its Cmd/Ctrl+Enter shortcut.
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
	sourceErrKeys := []string{"请至少选择一个配置进行聚合", "所选来源配置在聚合期间已变更、归档或删除，请重试"}
	sourceBad := func() bool {
		msg := f.cfgError.Get()
		lang := string(w.appearance.resolvedLang.Get())
		for _, key := range sourceErrKeys {
			if msg == i18n.T(lang, key) {
				return true
			}
		}
		return false
	}
	banner := func() string {
		msg := f.cfgError.Get()
		if msg == "" {
			return ""
		}
		if sourceBad() || a.cfgErrorShowsAdvanced(w, f) {
			return ""
		}
		return msg
	}
	message := func() string {
		if sourceBad() {
			return f.cfgError.Get()
		}
		return ""
	}
	a.renderConfigFormShellWithAlert(w, f, "add-merge-scroll", inWindow, banner, func() {
		configFormColumns(func() {
			ui.Field(langNow("配置名称"), func() {
				lobeInput(f.title, tr("例如：聚合配置"), f.cfgBusy.Get, staticBool(false)).
					OnChange(func() { a.addSetString(f, f.title, &a.formTitle) })
			})
			a.renderMergeSourcePicker(w, f, "merge-src", langNow("选择要聚合的配置（按选择顺序优先）"), message, f.cfgBusy.Get)
		}, func() {
			a.renderConfigDisplaySwitches(w, f, "add-mrg", true, true, true, f.cfgBusy.Get)
		})
		a.renderConfigAdvancedSection(w, f, "add-mrg", f.advancedOpen, false, false, f.cfgBusy.Get, false)
	}, func() {
		a.renderAddConfigCancel(w, f)
		lbl := func() string {
			if f.cfgBusy.Get() {
				return i18n.TForLang(w.appearance.resolvedLang.Get(), "正在聚合...")
			}
			return i18n.TForLang(w.appearance.resolvedLang.Get(), "保存")
		}
		lobeButton(lbl, action.ButtonProps{Variant: action.Primary}, f.cfgBusy.Get).OnClick(a.submitMergeConfigAsync)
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

func (a *app) setMergeSelected(f *modalFormSignals, id string, on bool) {
	sel := slices.Clone(f.mergeSelected.Peek())
	if on {
		if !slices.Contains(sel, id) {
			sel = append(sel, id)
		}
	} else {
		sel = slices.DeleteFunc(sel, func(x string) bool { return x == id })
	}
	f.mergeSelected.Set(sel)
	if f.cfgMode.Peek() == 2 {
		a.editCfgMergeSelectedIDs = sel
		a.clearFormError(&a.editCfgError)
		return
	}
	a.mergeSelectedIDs = sel
	a.clearFormError(&a.formError)
}

func (a *app) moveMergeSelected(f *modalFormSignals, id string, delta int) {
	sel := slices.Clone(f.mergeSelected.Peek())
	idx := slices.Index(sel, id)
	if idx < 0 {
		return
	}
	next := idx + delta
	if next < 0 || next >= len(sel) {
		return
	}
	sel[idx], sel[next] = sel[next], sel[idx]
	f.mergeSelected.Set(sel)
	if f.cfgMode.Peek() == 2 {
		a.editCfgMergeSelectedIDs = sel
		a.clearFormError(&a.editCfgError)
		return
	}
	a.mergeSelectedIDs = sel
	a.clearFormError(&a.formError)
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
			}).OnShortcut(0, ui.KeyEscape, func() {
				f.mergeQuery.Set("")
				a.mergeSearchQuery = ""
				a.publishUI(changeModal)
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
	checked := ui.NewSignal(slices.Contains(f.mergeSelected.Peek(), it.id))
	rowLabel := func() string {
		sel := f.mergeSelected.Get()
		base := fmt.Sprintf(i18n.TForLang(w.appearance.resolvedLang.Get(), "%s（%d 频道）"), it.label, it.count)
		if idx := slices.Index(sel, it.id); idx >= 0 {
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
		ui.Watch(func() bool { return slices.Contains(f.mergeSelected.Get(), it.id) }, func(selected, _ bool) {
			checked.Set(selected)
		})
		ui.Show(func() bool {
			sel := f.mergeSelected.Get()
			return slices.Index(sel, it.id) >= 0 && len(sel) > 1
		}, func() {
			lobeStyledActionIcon(lucide.ArrowUp(), action.ActionIconProps{
				Variant:   action.ActionIconBorderless,
				Size:      theme.Small,
				TitleText: tr("上移"),
			}, func() bool {
				sel := f.mergeSelected.Get()
				return disabled() || slices.Index(sel, it.id) <= 0
			}).Style(s.NoShrink(true)).OnClick(func() { a.moveMergeSelected(f, it.id, -1) })
			lobeStyledActionIcon(lucide.ArrowDown(), action.ActionIconProps{
				Variant:   action.ActionIconBorderless,
				Size:      theme.Small,
				TitleText: tr("下移"),
			}, func() bool {
				sel := f.mergeSelected.Get()
				i := slices.Index(sel, it.id)
				return disabled() || i < 0 || i >= len(sel)-1
			}).Style(s.NoShrink(true)).OnClick(func() { a.moveMergeSelected(f, it.id, 1) })
		})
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
			a.commitPreparedNewConfigForEpoch(epoch, prepared, expectedDeps, a.uiCompletion(changeModal|changeCatalog|changeNotices), func(saved *model.Config) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.closeAddConfigModal()
				}
				finishSubmit()
				a.setNotice(fmt.Sprintf(tr("已创建聚合配置「%s」（%d 个频道）"), saved.DisplayTitle(), saved.ChannelCount), false)
			}, func(saveErr error) {
				finishSubmit()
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

func (a *app) renderAddXtreamForm(w *windowSignals, f *modalFormSignals, inWindow bool) {
	tr := trFunc(w)
	langNow := func(key string) string { return i18n.TForLang(w.appearance.resolvedLang.Peek(), key) }
	urlErrKey := "请输入有效的 http:// 或 https:// 服务地址"
	missingKey := "请完整填写服务地址、用户名和密码"
	urlBad := func() bool { return f.cfgError.Get() == i18n.TForLang(w.appearance.resolvedLang.Get(), urlErrKey) }
	missing := func() bool { return f.cfgError.Get() == i18n.TForLang(w.appearance.resolvedLang.Get(), missingKey) }
	urlInvalid := func() bool {
		return urlBad() || missing() && strings.TrimSpace(f.url.Get()) == ""
	}
	userMissing := func() bool {
		return missing() && strings.TrimSpace(f.username.Get()) == ""
	}
	passwordMissing := func() bool {
		return missing() && strings.TrimSpace(f.password.Get()) == ""
	}
	banner := func() string {
		msg := f.cfgError.Get()
		if msg == "" {
			return ""
		}
		if urlBad() || a.cfgErrorShowsAdvanced(w, f) {
			return ""
		}
		return msg
	}
	a.renderConfigFormShellWithAlert(w, f, "add-xt-scroll", inWindow, banner, func() {
		configFormColumns(func() {
			ui.Field(langNow("服务地址 *"), func() {
				lobeInput(f.url, tr("http://域名或IP:端口"), f.cfgBusy.Get, urlInvalid).
					OnChange(func() { a.addSetString(f, f.url, &a.formURL) }).
					OnSubmit(func() {
						if !f.cfgBusy.Get() {
							a.submitXtreamConfig()
						}
					})
			}).Invalid(urlInvalid).Error(func() string {
				if urlBad() {
					return f.cfgError.Get()
				}
				return ""
			})
			configFormFieldRow(w, func() {
				ui.Field(langNow("用户名 *"), func() {
					lobeInput(f.username, staticStr("username"), f.cfgBusy.Get, userMissing).
						OnChange(func() { a.addSetString(f, f.username, &a.formUsername) }).
						OnSubmit(func() {
							if !f.cfgBusy.Get() {
								a.submitXtreamConfig()
							}
						})
				}).Invalid(userMissing)
			}, func() {
				ui.Field(langNow("密码 *"), func() {
					lobePasswordInput(f.password, staticStr("password"), f.cfgBusy.Get, passwordMissing).
						OnChange(func() { a.addSetString(f, f.password, &a.formPassword) }).
						OnSubmit(func() {
							if !f.cfgBusy.Get() {
								a.submitXtreamConfig()
							}
						})
				}).Invalid(passwordMissing)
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
		a.renderAddConfigCancel(w, f)
		lbl := func() string {
			if f.cfgBusy.Get() {
				return i18n.TForLang(w.appearance.resolvedLang.Get(), "正在连接...")
			}
			return i18n.TForLang(w.appearance.resolvedLang.Get(), "保存")
		}
		lobeButton(lbl, action.ButtonProps{Variant: action.Primary}, f.cfgBusy.Get).OnClick(a.submitXtreamConfig)
	})
}

func (a *app) renderAddStalkerForm(w *windowSignals, f *modalFormSignals, inWindow bool) {
	tr := trFunc(w)
	langNow := func(key string) string { return i18n.TForLang(w.appearance.resolvedLang.Peek(), key) }
	urlErrKey := "请输入有效的 http:// 或 https:// Portal 地址"
	missingKey := "请填写 Portal 地址和 MAC 地址"
	macErrKey := "请输入有效的 MAC 地址（如 00:1A:79:00:00:01）"
	urlBad := func() bool { return f.cfgError.Get() == i18n.TForLang(w.appearance.resolvedLang.Get(), urlErrKey) }
	missing := func() bool { return f.cfgError.Get() == i18n.TForLang(w.appearance.resolvedLang.Get(), missingKey) }
	macBad := func() bool { return f.cfgError.Get() == i18n.TForLang(w.appearance.resolvedLang.Get(), macErrKey) }
	urlInvalid := func() bool { return urlBad() || missing() && strings.TrimSpace(f.url.Get()) == "" }
	macInvalid := func() bool {
		return macBad() || missing() && normalizeStalkerMAC(strings.TrimSpace(f.mac.Get())) == ""
	}
	banner := func() string {
		msg := f.cfgError.Get()
		if msg == "" {
			return ""
		}
		if urlBad() || macBad() || a.cfgErrorShowsAdvanced(w, f) {
			return ""
		}
		return msg
	}
	a.renderConfigFormShellWithAlert(w, f, "add-sp-scroll", inWindow, banner, func() {
		configFormColumns(func() {
			ui.Field(langNow("Portal 地址 *"), func() {
				lobeInput(f.url, staticStr("http://portal.example.com/c/"), f.cfgBusy.Get, urlInvalid).
					OnChange(func() { a.addSetString(f, f.url, &a.formURL) }).
					OnSubmit(func() {
						if !f.cfgBusy.Get() {
							a.submitStalkerConfig()
						}
					})
			}).Invalid(urlInvalid).Error(func() string {
				if urlBad() {
					return f.cfgError.Get()
				}
				return ""
			})
			ui.Field(langNow("MAC 地址 *"), func() {
				lobeInput(f.mac, staticStr("00:1A:79:XX:XX:XX"), f.cfgBusy.Get, macInvalid).
					OnChange(func() { a.addSetString(f, f.mac, &a.formMAC) }).
					OnSubmit(func() {
						if !f.cfgBusy.Get() {
							a.submitStalkerConfig()
						}
					})
			}).Invalid(macInvalid).Error(func() string {
				if macBad() {
					return f.cfgError.Get()
				}
				return ""
			})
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
		a.renderAddConfigCancel(w, f)
		lbl := func() string {
			if f.cfgBusy.Get() {
				return i18n.TForLang(w.appearance.resolvedLang.Get(), "正在握手...")
			}
			return i18n.TForLang(w.appearance.resolvedLang.Get(), "保存")
		}
		lobeButton(lbl, action.ButtonProps{Variant: action.Primary}, f.cfgBusy.Get).OnClick(a.submitStalkerConfig)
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
			a.rebindPreparedConfigProxy(prepared)
			a.commitPreparedNewConfigForEpoch(epoch, prepared, nil, a.uiCompletion(changeModal|changeCatalog|changeNotices), func(saved *model.Config) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.closeAddConfigModal()
				}
				finishSubmit()
				a.setNotice(fmt.Sprintf(tr("已添加订阅「%s」（%d 个频道）"), saved.DisplayTitle(), saved.ChannelCount), false)
			}, func(saveErr error) {
				finishSubmit()
				if a.addModalOpen && a.addModalGen == myGen {
					a.addModalBusy = false
					a.formError = tr("保存失败：") + saveErr.Error()
				}
			})
		})
	}()
}

func (a *app) submitXtreamConfig() {
	defer a.publishUI(changeModal | changeCatalog | changeNotices)
	if a.addConfigSubmitBlocked() {
		return
	}
	if !a.validateAddConfigEPGURL() || !a.validateAddConfigHeaders() {
		return
	}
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
		a.formError = scrubModalErrorCredentials(clientErr.Error())
		return
	}
	reqCtx := a.addConfigRequestContext()

	myGen := a.addModalGen
	seq := a.nextConfigSeq()
	// The submit supersedes any standalone 检测链接 probe still in flight, so its late
	// classification cannot re-enable the form while this import is writing (BUG-018).
	epoch := a.storeEpoch.Load()
	submitSeq := a.beginAddConfigSubmit()
	finishSubmit := func() { a.endAddConfigSubmit(submitSeq) }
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
				finishSubmit()
				a.formError = tr("Xtream 导入失败：") + scrubModalErrorCredentials(err.Error())
				return
			}
			a.rebindPreparedConfigProxy(prepared)
			a.commitPreparedNewConfigForEpoch(epoch, prepared, nil, a.uiCompletion(changeModal|changeCatalog|changeNotices), func(saved *model.Config) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.closeAddConfigModal()
				}
				finishSubmit()
				a.setNotice(fmt.Sprintf(tr("已导入 Xtream「%s」（%d 个频道）"), saved.DisplayTitle(), saved.ChannelCount), false)
			}, func(saveErr error) {
				finishSubmit()
				if a.addModalOpen && a.addModalGen == myGen {
					a.addModalBusy = false
					a.formError = tr("保存失败：") + saveErr.Error()
				}
			})
		})
	}()
}

func (a *app) submitStalkerConfig() {
	defer a.publishUI(changeModal | changeCatalog | changeNotices)
	if a.addConfigSubmitBlocked() {
		return
	}
	if !a.validateAddConfigEPGURL() || !a.validateAddConfigHeaders() {
		return
	}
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
		a.formError = scrubModalErrorCredentials(clientErr.Error())
		return
	}
	reqCtx := a.addConfigRequestContext()

	myGen := a.addModalGen
	seq := a.nextConfigSeq()
	// The submit supersedes any standalone 检测链接 probe still in flight, so its late
	// classification cannot re-enable the form while this import is writing (BUG-018).
	epoch := a.storeEpoch.Load()
	submitSeq := a.beginAddConfigSubmit()
	finishSubmit := func() { a.endAddConfigSubmit(submitSeq) }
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
				finishSubmit()
				a.formError = tr("Stalker 导入失败：") + scrubModalErrorCredentials(err.Error())
				return
			}
			a.rebindPreparedConfigProxy(prepared)
			a.commitPreparedNewConfigForEpoch(epoch, prepared, nil, a.uiCompletion(changeModal|changeCatalog|changeNotices), func(saved *model.Config) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.closeAddConfigModal()
				}
				finishSubmit()
				a.setNotice(fmt.Sprintf(tr("已导入 Stalker「%s」（%d 个频道）"), saved.DisplayTitle(), saved.ChannelCount), false)
			}, func(saveErr error) {
				finishSubmit()
				if a.addModalOpen && a.addModalGen == myGen {
					a.addModalBusy = false
					a.formError = tr("保存失败：") + saveErr.Error()
				}
			})
		})
	}()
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
	// Only the fallback sheet needs the inline title; the independent config
	// window draws 修改配置 in its own title bar.
	if !inWindow {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8), s.Padding(0, 0, 4, 0)).Children(func() {
			ui.Text(tr("修改配置")).Style(s.FontSize(15), s.FontWeight(600), a9HeadingTextStyle(), s.SingleLine(true))
			lobeTag(func() string {
				return editConfigTypeTag(f.cfgType.Get(), w.appearance.resolvedLang.Get())
			}, "", display.TagFilled).Style(s.NoShrink(true))
			ui.Spacer()
		})
	}

	titleErrKey := "配置名称不能为空"
	urlErrKeys := []string{
		"订阅地址必须为有效的 http:// 或 https:// 地址",
		"服务地址必须为有效的 http:// 或 https:// 地址",
		"Portal 地址必须为有效的 http:// 或 https:// 地址",
	}
	credentialKeys := []string{"请完整填写服务地址、用户名和密码", "请填写 Portal 地址和 MAC 地址"}
	mergeKeys := []string{"请至少选择一个有效的来源配置", "部分来源配置已被删除或归档，请重新选择"}
	titleBad := func() bool { return f.cfgError.Get() == i18n.TForLang(w.appearance.resolvedLang.Get(), titleErrKey) }
	urlBad := func() bool {
		msg := f.cfgError.Get()
		lang := string(w.appearance.resolvedLang.Get())
		for _, key := range urlErrKeys {
			if msg == i18n.T(lang, key) {
				return true
			}
		}
		return false
	}
	credentialsMissing := func() bool {
		msg := f.cfgError.Get()
		lang := string(w.appearance.resolvedLang.Get())
		for _, key := range credentialKeys {
			if msg == i18n.T(lang, key) {
				return true
			}
		}
		return false
	}
	mergeBad := func() bool {
		msg := f.cfgError.Get()
		lang := string(w.appearance.resolvedLang.Get())
		for _, key := range mergeKeys {
			if msg == i18n.T(lang, key) {
				return true
			}
		}
		return false
	}
	advancedBad := func() bool { return a.cfgErrorShowsAdvanced(w, f) }
	banner := func() string {
		msg := f.cfgError.Get()
		if msg == "" {
			return ""
		}
		if credentialsMissing() || (!titleBad() && !advancedBad() && !urlBad() && !mergeBad()) {
			return msg
		}
		return ""
	}
	empty := func(v string) bool { return strings.TrimSpace(v) == "" }
	message := func() string {
		if mergeBad() {
			return f.cfgError.Get()
		}
		return ""
	}
	// The type-dependent switches and advanced section used to freeze the type
	// the form was first built with. Switching to another config while the form
	// stays open (or a live projection changing cfgCanRefresh) must rebuild them,
	// so they are keyed on the form's type signals rather than read once.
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
				}).Error(func() string {
					if titleBad() {
						return f.cfgError.Get()
					}
					return ""
				})

				urlInvalid := func() bool {
					return urlBad() || credentialsMissing() && empty(f.url.Get())
				}
				ui.Dynamic(func() {
					switch f.cfgType.Get() {
					case model.ConfigTypeRemote:
						ui.Field(langNow("订阅地址 *"), func() {
							input(f.url, &a.editCfgURL, urlInvalid)
						}).Error(func() string {
							if urlBad() {
								return f.cfgError.Get()
							}
							return ""
						})
					case model.ConfigTypeXtream:
						ui.Field(langNow("服务地址 *"), func() {
							input(f.url, &a.editCfgURL, urlInvalid)
						}).Error(func() string {
							if urlBad() && !credentialsMissing() {
								return f.cfgError.Get()
							}
							return ""
						})
						configFormFieldRow(w, func() {
							ui.Field(langNow("用户名 *"), func() {
								input(f.username, &a.editCfgUsername, func() bool {
									return credentialsMissing() && empty(f.username.Get())
								})
							})
						}, func() {
							ui.Field(langNow("密码 *"), func() {
								lobePasswordInput(f.password, staticStr(""), staticBool(false), func() bool {
									return credentialsMissing() && empty(f.password.Get())
								}).
									OnChange(func() { a.editSetString(f, f.password, &a.editCfgPassword) }).
									OnSubmit(a.submitEditConfigPrimary)
							})
						})
					case model.ConfigTypeStalker:
						ui.Field(langNow("Portal 地址 *"), func() {
							input(f.url, &a.editCfgURL, urlInvalid)
						}).Error(func() string {
							if urlBad() && !credentialsMissing() {
								return f.cfgError.Get()
							}
							return ""
						})
						ui.Field(langNow("MAC 地址 *"), func() {
							input(f.password, &a.editCfgPassword, func() bool {
								return credentialsMissing() && empty(f.password.Get())
							})
						})
					case model.ConfigTypeMerge:
						a.renderMergeSourcePicker(w, f, "ecfg-merge", langNow("聚合成员（按顺序优先）"), message, staticBool(false))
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
				a.renderConfigAdvancedSection(w, f, "ecfg", f.advancedOpen,
					!isMerge, !isMerge, staticBool(false), true)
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

// epgSourceState captures the config fields that decide which EPG requests the
// live player issues: the guide URL, per-channel TVG guides, fetch headers and
// account credentials, the proxy route, and (for a merge) its member list.
type epgSourceState struct {
	epgURL      string
	urlTvgs     []string
	headers     map[string]string
	remoteURL   string
	username    string
	password    string
	proxyID     string
	directProxy bool
	mergeIDs    []string
}

func captureEPGSourceState(cfg *model.Config) epgSourceState {
	if cfg == nil {
		return epgSourceState{}
	}
	var headers map[string]string
	if len(cfg.Headers) > 0 {
		headers = make(map[string]string, len(cfg.Headers))
		for k, v := range cfg.Headers {
			headers[k] = v
		}
	}
	return epgSourceState{
		epgURL:      cfg.EPGURL,
		urlTvgs:     slices.Clone(cfg.URLTvgs),
		headers:     headers,
		remoteURL:   cfg.RemoteURL,
		username:    cfg.Username,
		password:    cfg.Password,
		proxyID:     cfg.ProxyID,
		directProxy: cfg.DirectProxy(),
		mergeIDs:    slices.Clone(cfg.MergeSourceIDs),
	}
}

func (s epgSourceState) sameAs(o epgSourceState) bool {
	return s.epgURL == o.epgURL &&
		slices.Equal(s.urlTvgs, o.urlTvgs) &&
		maps.Equal(s.headers, o.headers) &&
		s.remoteURL == o.remoteURL &&
		s.username == o.username &&
		s.password == o.password &&
		s.proxyID == o.proxyID &&
		s.directProxy == o.directProxy &&
		slices.Equal(s.mergeIDs, o.mergeIDs)
}

// reloadEditedConfigEPG reloads the live guide when an edit changed how the
// playing config (or a member of the playing merge) supplies EPG. A merge row
// draws guide URLs, Xtream credentials and headers from every member, so a
// member edit changes the player's request set even though the playing config's
// own EPGURL did not change. Unrelated edits are a no-op.
func (a *app) reloadEditedConfigEPG(cfg *model.Config, prev epgSourceState) {
	if cfg == nil || captureEPGSourceState(cfg).sameAs(prev) {
		return
	}
	if cfg.ID == a.player.configID {
		a.reloadLiveSettingsEPG()
		return
	}
	if playing := a.findConfigByID(a.player.configID); playing != nil &&
		playing.Type == model.ConfigTypeMerge &&
		slices.Contains(playing.MergeSourceIDs, cfg.ID) {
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

// reloadAfterEditConfigConflict reports the localized conflict notice for a save whose form
// metadata no longer matches what is stored, reloads the persisted state, and re-bases the
// still-open form on the fresh row so the user's next save is meaningful.
func (a *app) reloadAfterEditConfigConflict() {
	a.editCfgError = i18n.T(a.settings.language, "配置已被其他操作修改，已重新载入最新内容，请确认后重试")
	a.reloadFromStore()
	if fresh := a.findConfigByID(a.editCfgID); fresh != nil {
		a.loadEditConfigFields(fresh)
		a.setEditConfigOrigin(fresh)
	}
	a.publishUI(changeModal | changeCatalog)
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

// stalkerConnectionEdit captures, on the UI thread, everything the connection save needs:
// the config identity, the selection flag to preserve, the metadata baseline the form loaded
// and the metadata it writes. The worker below never reads app state, a.settings or any modal
// field, so it cannot race a language change, a reopen or a close (BUG-025).
type stalkerConnectionEdit struct {
	id        string
	selected  bool
	origin    model.Config
	hasOrigin bool
	meta      *model.Config
}

// runStalkerConnectionWrite rewrites every Stalker channel of id to the form's portal/MAC and
// persists the row with a CAS loop, entirely off the UI thread. It returns the row it wrote
// for the caller to publish on the UI thread.
func runStalkerConnectionWrite(st *store.Store, lang string, edit stalkerConnectionEdit) (*model.Config, error) {
	tr := func(key string) string { return i18n.T(lang, key) }
	// A cold-start config is a metadata-only summary: its in-memory channel slice is empty
	// even though channels_json in SQLite is not, and its summary rev already matches the
	// stored row. Cloning it would persist an empty channel list, and because the rev still
	// matches, the CAS conflict that would reload the full row never fires. Load the
	// persisted row before the first attempt (and on every retry), and abort visibly when it
	// cannot be read rather than overwrite saved channels with an empty list.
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
	// Save the channel identities and connection metadata in the same revision.
	// Retry with the current channel list if a refresh commits before this edit, but only while
	// the stored metadata still matches the form's baseline (or the values this form writes):
	// a retry must never re-apply stale form metadata over a restore or another edit.
	for attempt := range 4 {
		if attempt > 0 {
			if base, err = loadBase(); err != nil {
				return nil, err
			}
		}
		if edit.hasOrigin && !configMetadataMatchesEditBaseline(base, &edit.origin, edit.meta) {
			return nil, store.ErrConfigConflict
		}
		cp := cloneConfig(base)
		applyConfigMetadata(cp, edit.meta, base.Rev)
		for _, ch := range cp.Channels {
			if strings.TrimSpace(ch[model.KeyStalkerCmd]) == "" {
				continue
			}
			ch[model.KeyStalkerPortal] = cp.RemoteURL
			ch[model.KeyStalkerMAC] = cp.Password
			delete(ch, model.KeyStalkerEndpt)
			ch.RecomputeKey()
		}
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

// saveEditedStalkerConnection persists a portal/MAC change synchronously. It is the headless
// path (no dispatcher) and the fallback for an app without a store.
func (a *app) saveEditedStalkerConnection(cur, meta *model.Config) error {
	st := a.store
	if st == nil {
		cp := cloneConfig(cur)
		applyConfigMetadata(cp, meta, cur.Rev)
		for _, ch := range cp.Channels {
			if strings.TrimSpace(ch[model.KeyStalkerCmd]) == "" {
				continue
			}
			ch[model.KeyStalkerPortal] = cp.RemoteURL
			ch[model.KeyStalkerMAC] = cp.Password
			delete(ch, model.KeyStalkerEndpt)
			ch.RecomputeKey()
		}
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
	written, err := runStalkerConnectionWrite(st, a.settings.language, edit)
	if err != nil {
		return fmt.Errorf("%s%w", a.locText("保存失败："), err)
	}
	if written == nil {
		// A nil snapshot with no error means the row disappeared under the write;
		// surface it as a conflict instead of panicking on the dereference.
		return fmt.Errorf("%s%w", a.locText("保存失败："), store.ErrConfigConflict)
	}
	*cur = *written
	a.markConfigChannelsLoaded(cur.ID)
	return nil
}

// saveEditedStalkerConnectionAsync runs the same connection save on a worker goroutine so a
// 10k-channel playlist is never cloned, marshaled and CAS-committed on the UI thread (BUG-025),
// and publishes the result back on the UI thread bound to the form generation that started it.
func (a *app) saveEditedStalkerConnectionAsync(cur, meta *model.Config, andRefresh bool) {
	lang := a.settings.language
	tr := func(key string) string { return i18n.T(lang, key) }
	id, formGen := cur.ID, a.addModalGen
	origin, hasOrigin := a.editConfigOrigin()
	edit := stalkerConnectionEdit{id: id, selected: cur.Selected, origin: origin, hasOrigin: hasOrigin, meta: meta}
	st := a.store
	epoch := a.storeEpoch.Load()
	if !a.beginModalWriteForConfig(id, formGen) {
		return
	}
	if !a.beginStoreWrite() {
		a.endModalWrite(modalWriteEditConfig, formGen)
		a.editCfgError = tr("应用正在退出")
		return
	}
	beforeWrite := a.testBeforeStoreWrite
	a.editCfgError = ""
	go func() {
		var written *model.Config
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
			written, err = runStalkerConnectionWrite(st, lang, edit)
		}()
		a.dispatchUI(changeModal|changeCatalog|changeNotices, func() {
			a.endModalWrite(modalWriteEditConfig, formGen)
			formCurrent := a.editCfgModalOpen && a.editCfgID == id && a.addModalGen == formGen
			if restoreRefused {
				a.modalStoreRestoreRefusal(lang, &a.editCfgError, formCurrent)
				return
			}
			if a.storeEpoch.Load() != epoch || a.storeRestorePending.Load() {
				return
			}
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
			// A write that returned neither a config nor an error (the store was
			// replaced under the write) must not be dereferenced or reported as a
			// success that never happened.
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
	}()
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

// channelFormInput binds one shared channel-form text field to the add or edit
// draft, depending on the editor on screen.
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
			urlErrKey := "请输入有效的直播流地址（http/https/rtsp/rtmp/rtp 等）"
			fusionErrKey := "请填写有效的视频流地址与音频流地址"
			urlBad := func() bool { return f.chError.Get() == i18n.TForLang(w.appearance.resolvedLang.Get(), urlErrKey) }
			fusionBad := func() bool { return f.chError.Get() == i18n.TForLang(w.appearance.resolvedLang.Get(), fusionErrKey) }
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
								}).Error(func() string {
									if urlBad() {
										return f.chError.Get()
									}
									return ""
								})
								configFormFieldRow(w, func() {
									ui.Field(langNow("频道名称"), func() {
										a.channelFormInput(f, f.chName, &a.chFormName, &a.editChName, tr("例如：CCTV-1"), staticBool(false), submit)
									})
								}, func() {
									ui.Field(langNow("分组名称"), func() {
										a.channelFormInput(f, f.chGroup, &a.chFormGroup, &a.editChGroup, tr("留空归入「未分类」"), staticBool(false), submit)
									})
								})
								configFormFieldRow(w, func() {
									ui.Field("EPG ID (tvg-id)", func() {
										a.channelFormInput(f, f.chTvgID, &a.chFormTvgID, &a.editChTvgID, tr("可选"), staticBool(false), submit)
									})
								}, func() {
									ui.Field(langNow("EPG 名称 (tvg-name)"), func() {
										a.channelFormInput(f, f.chTvgName, &a.chFormTvgName, &a.editChTvgName, tr("可选"), staticBool(false), submit)
									})
								})
								ui.Field(langNow("台标链接 (tvg-logo)"), func() {
									ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
										ui.Column().Style(s.Grow(1), s.MinWidth(s.Px(0))).Children(func() {
											a.channelLogoFormInput(f, f.chLogo, &a.chFormLogo, &a.editChLogo, &a.chFormLogoRev, tr("https://...（可选）"), submit)
										})
										a.renderChannelLogoImportButton(w)
									})
								})
								configFormFieldRow(w, func() {
									ui.Field("User-Agent", func() {
										a.channelFormInput(f, f.chUA, &a.chFormUA, &a.editChUA, tr("可选"), staticBool(false), submit)
									})
								}, func() {
									ui.Field("Referer", func() {
										a.channelFormInput(f, f.chReferer, &a.chFormReferer, &a.editChReferer, tr("可选"), staticBool(false), submit)
									})
								})
								ui.Field(langNow("自定义请求头 (每行 Key: Value)"), func() {
									lobeTextArea(f.chHeaders, tr("每行一条 Key: Value"), 2, 4, func() bool { return f.chBusy.Get() }, staticBool(false)).
										OnChange(func() { a.chSetString(f, f.chHeaders, &a.chFormHeaders, &a.editChHeaders) })
								})
								configFormFieldRow(w, func() {
									ui.Field(langNow("回看模式 (catchup)"), func() {
										lobeSelectOptions(f.chCatchup,
											func() []field.SelectOption {
												return catchupModeSelectOptions(string(w.appearance.resolvedLang.Peek()), f.chCatchup.Peek())
											}, 0, func() bool { return f.chBusy.Get() },
											func(string) {
												a.chSetString(f, f.chCatchup, &a.chFormCatchup, &a.editChCatchup)
											})
									})
								}, func() {
									ui.Field(langNow("回看地址模板 (catchup-source)"), func() {
										a.channelFormInput(f, f.chCatchupSource, &a.chFormCatchupSource, &a.editChCatchupSource, tr("可选"), staticBool(false), submit)
									})
								})
								configFormFieldRow(w, func() {
									ui.Field(langNow("HTTP 代理"), func() {
										a.channelFormInput(f, f.chHTTPProxy, &a.chFormHTTPProxy, &a.editChHTTPProxy, tr("host:port（可选）"), staticBool(false), submit)
									})
								}, func() {
									ui.Field(langNow("SOCKS5 代理"), func() {
										a.channelFormInput(f, f.chSOCKS5Proxy, &a.chFormSOCKS5Proxy, &a.editChSOCKS5Proxy, tr("host:port（可选）"), staticBool(false), submit)
									})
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
								}).Error(func() string {
									if videoBad() {
										return f.chError.Get()
									}
									return ""
								})
								ui.Field(langNow("音频流地址 *"), func() {
									a.channelAddFormInput(f, f.chFusAudio, &a.chFusionAudioURL, tr("http://...（独立音轨源）"), audioBad, submit)
								}).Error(func() string {
									if audioBad() && !videoBad() {
										return f.chError.Get()
									}
									return ""
								})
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

func (a *app) submitSingleChannel() {
	defer a.publishUI(changeModal | changeCatalog | changeNotices)
	if a.addChannelModalWriteInFlight() {
		return
	}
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
	rawURL := strings.TrimSpace(a.chFormURL)
	if !m3u.IsSupportedStreamURL(rawURL) {
		a.channelFormError = tr("请输入有效的直播流地址（http/https/rtsp/rtmp/rtp 等）")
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
		model.KeyURL:        rawURL,
		model.KeyName:       strings.TrimSpace(a.chFormName),
		model.KeyGroupTitle: group,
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

	// With a dispatcher the whole append (hydrate, clone, normalize, marshal, CAS retry) runs
	// on a worker and the modal closes from its completion, so a 10k-channel playlist never
	// freezes the UI thread (BUG-025). Headless callers keep the synchronous path.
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
	if a.addChannelModalWriteInFlight() {
		return false
	}
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	cur := a.findConfigByID(a.channelModalCfgID)
	if cur == nil {
		a.channelFormError = tr("目标配置不存在")
		return false
	}
	if !isConfigWritable(cur) {
		a.channelFormError = tr("仅本地配置和空白配置支持手动添加频道")
		return false
	}
	if favCh == nil {
		a.channelFormError = tr("目标收藏频道无效")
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
	if a.addChannelModalWriteInFlight() {
		return
	}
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
	group, groupErr := a.validateChannelFormGroup(a.chFormGroup)
	if groupErr != "" {
		a.channelFormError = groupErr
		return
	}
	ch := model.Channel{
		model.KeyURL:         vid,
		model.KeyName:        name,
		model.KeyGroupTitle:  group,
		model.KeyIsFusion:    "1",
		model.KeyFusionVideo: vid,
		model.KeyFusionAudio: aud,
		model.KeyVideoDelay:  strconv.Itoa(int(a.chFusionVideoDelay)),
		model.KeyAudioDelay:  strconv.Itoa(int(a.chFusionAudioDelay)),
	}
	if a.runsModalWritesAsync() {
		a.commitAddedChannelToConfigAsync(cur, ch, nil)
		return
	}
	if a.commitAddedChannelToConfig(cur, ch) {
		a.closeAddChannelModal()
	}
}

func (a *app) commitAddedChannelToConfig(cur *model.Config, ch model.Channel) bool {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	prefix := tr("已添加频道「")
	if a.store != nil {
		finish, err := a.beginUIStoreWrite("保存失败：")
		if err != nil {
			a.channelFormError = err.Error()
			return false
		}
		defer finish()
	}
	// Adding one channel to a lazy cold-start config must first load its saved channel
	// list: saving the summary's empty slice would replace every existing channel. Abort
	// with a visible error if the persisted row cannot be read.
	if a.store != nil && !a.ensureConfigChannelsLoaded(cur.ID) {
		a.channelFormError = tr("读取配置失败，请重试")
		return false
	}
	const maxAttempts = 4
	for attempt := 0; attempt < maxAttempts; attempt++ {
		cp := cloneConfig(cur)
		if err := source.AddSingleChannel(cp, ch); err != nil {
			a.channelFormError = err.Error()
			return false
		}
		if a.store == nil {
			cp.Selected = cur.Selected
			*cur = *cp
			a.markConfigChannelsLoaded(cur.ID)
			a.bumpConfigRev(cur.ID)
			a.setNotice(prefix+ch.Name()+playerClosingQuote(prefix), false)
			return true
		}
		prep, prepErr := store.PrepareConfigSaveNormalized(cp)
		if prepErr != nil {
			a.channelFormError = tr("保存失败：") + prepErr.Error()
			return false
		}
		newRev, err := a.store.SavePreparedConfigCAS(prep, cur.Rev)
		if err == nil {
			cp.Selected = cur.Selected
			cp.Rev = newRev
			*cur = *cp
			a.markConfigChannelsLoaded(cur.ID)
			a.bumpConfigRev(cur.ID)
			a.setNotice(prefix+ch.Name()+playerClosingQuote(prefix), false)
			return true
		}
		if !errors.Is(err, store.ErrConfigConflict) {
			a.channelFormError = tr("保存失败：") + err.Error()
			return false
		}
		fresh, getErr := a.store.GetConfig(cur.ID)
		if getErr != nil {
			a.channelFormError = tr("目标配置不存在或已被删除")
			return false
		}
		fresh.NormalizeDefaults()
		fresh.Selected = cur.Selected
		*cur = *fresh
		a.markConfigChannelsLoaded(cur.ID)
		a.bumpConfigRev(cur.ID)
		if !isConfigWritable(cur) {
			a.channelFormError = tr("仅本地配置和空白配置支持手动添加频道")
			return false
		}
	}
	a.channelFormError = tr("目标配置正在被其他操作修改，请重试")
	return false
}

// addChannelWrite captures, on the UI thread, the target config and the channel the Add
// Channel form is committing plus every localized string its result reports. The worker below
// reads it instead of app state, so a language change or a reopened modal cannot race it.
type addChannelWrite struct {
	cfgID    string
	formGen  uint64
	channel  model.Channel
	selected bool

	readFailed    string
	targetMissing string
	notWritable   string
	saveFailed    string
	busyRetry     string
}

// runAddChannelWrite appends one channel to a config's persisted playlist with the same
// 4-attempt CAS retry the synchronous path uses, entirely off the UI thread. It returns the
// row it committed, whether that commit changed the target at all, and any error to report.
func runAddChannelWrite(st *store.Store, w addChannelWrite) (next, observed *model.Config, err error) {
	var cur *model.Config
	if cur, err = st.GetConfig(w.cfgID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, observed, fmt.Errorf("%s", w.targetMissing)
		}
		return nil, observed, fmt.Errorf("%s", w.readFailed)
	}
	cur.NormalizeDefaults()
	cur.Selected = w.selected
	if !isConfigWritable(cur) {
		return nil, observed, fmt.Errorf("%s", w.notWritable)
	}
	const maxAttempts = 4
	for attempt := 0; attempt < maxAttempts; attempt++ {
		cp := cloneConfig(cur)
		if addErr := source.AddSingleChannel(cp, w.channel); addErr != nil {
			return nil, observed, addErr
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
		cur = fresh
		observed = fresh
		if !isConfigWritable(cur) {
			return nil, observed, fmt.Errorf("%s", w.notWritable)
		}
	}
	return nil, observed, fmt.Errorf("%s", w.busyRetry)
}

// commitAddedChannelToConfigAsync persists a playlist append on a worker. A favorite
// row supplies onAdded to mark that row complete while keeping the form open.
func (a *app) commitAddedChannelToConfigAsync(cur *model.Config, ch model.Channel, onAdded func()) bool {
	lang := a.settings.language
	tr := func(key string) string { return i18n.T(lang, key) }
	name := ch.Name()
	w := addChannelWrite{
		cfgID:         cur.ID,
		formGen:       a.channelModalGen,
		channel:       ch.Clone(),
		selected:      cur.Selected,
		readFailed:    tr("读取配置失败，请重试"),
		targetMissing: tr("目标配置不存在或已被删除"),
		notWritable:   tr("仅本地配置和空白配置支持手动添加频道"),
		saveFailed:    tr("保存失败："),
		busyRetry:     tr("目标配置正在被其他操作修改，请重试"),
	}
	if a.storeRestorePending.Load() {
		a.channelFormError = tr("正在导入...")
		return false
	}
	if !a.beginModalWrite(modalWriteAddChannel, w.formGen) {
		return false
	}
	a.channelFormError = ""
	st := a.store
	epoch := a.storeEpoch.Load()
	beforeWrite := a.testBeforeStoreWrite
	if !a.beginStoreWrite() {
		a.endModalWrite(modalWriteAddChannel, w.formGen)
		a.channelFormError = tr("应用正在退出")
		return false
	}
	go func() {
		var next, observed *model.Config
		var err error
		var restoreRefused bool
		func() {
			defer a.endStoreWrite()
			a.storeRestoreMu.RLock()
			defer a.storeRestoreMu.RUnlock()
			if a.storeEpoch.Load() != epoch {
				// Superseded by a completed restore; its reload owns the UI.
				return
			}
			// The hook runs under the read lock, like the SQLite write it stands
			// in for. A restore that committed during admission is already
			// visible as the epoch mismatch above; one that is still in its gap
			// has set the pending flag before waiting for the write lock.
			if beforeWrite != nil {
				beforeWrite()
			}
			if a.storeRestorePending.Load() {
				// Explicit refusal: the callback must not infer success from the
				// fact that a failed import clears the flag without bumping the epoch.
				restoreRefused = true
				return
			}
			next, observed, err = runAddChannelWrite(st, w)
		}()
		a.dispatchUI(changeModal|changeCatalog|changeNotices, func() {
			a.endModalWrite(modalWriteAddChannel, w.formGen)
			formCurrent := a.channelModalOpen && a.channelModalCfgID == w.cfgID &&
				a.channelModalGen == w.formGen
			if restoreRefused {
				a.modalStoreRestoreRefusal(lang, &a.channelFormError, formCurrent)
				return
			}
			if a.storeEpoch.Load() != epoch || a.storeRestorePending.Load() {
				return
			}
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
			prefix := tr("已添加频道「")
			a.setNotice(prefix+name+playerClosingQuote(prefix), false)
		})
	}()
	return true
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
		a.channelFormError = "输入内容为单个 HLS 流而非频道列表"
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
	lobeModalKeyed("modal-delete-cfg", f.deleteOpen, func() {
		a.dismissDeleteConfirm()
	}, func() {
		ui.DynamicOn(func() string { return string(w.appearance.resolvedLang.Get()) }, func(string) {
			title := func() string {
				prefix := i18n.TForLang(w.appearance.resolvedLang.Get(), "删除配置「")
				return prefix + f.deleteTitle.Get() + playerClosingQuote(prefix)
			}
			ui.Column().Style(a9ModalWidth(w, 420), s.Gap(12)).Children(func() {
				ui.Text(title).Style(s.FontSize(15), s.FontWeight(600), a9HeadingTextStyle())
				ui.Text(tr("删除后无法恢复，请问您确定删除该配置吗？")).Style(s.FontSize(13), a9SecondaryTextStyle(), s.MinWidth(s.Percent(100)))
				ui.Row().Style(s.Width(s.Fill), s.Justify(s.End), s.Gap(8)).Children(func() {
					action.Button(tr("取消"), action.ButtonProps{Variant: action.Filled}).AutoFocus().OnClick(func() {
						f.deleteOpen.Set(false)
						a.dismissDeleteConfirm()
					})
					action.Button(tr("确认删除"), action.ButtonProps{Variant: action.Default}).Style(a9ErrorTextStyle()).OnClick(func() {
						f.deleteOpen.Set(false)
						a.confirmDeleteRequested()
					})
				})
			})
		})
	})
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
			nameErrKey := "频道名称不能为空"
			urlErrKey := "请输入有效的直播流地址（http/https/rtsp/rtmp/rtp 等）"
			fusionErrKey := "请填写有效的视频流地址与音频流地址"
			videoDelayErrKey := "视频延迟必须为整数（毫秒）"
			audioDelayErrKey := "音频延迟必须为整数（毫秒）"
			tvgShiftErrKey := "EPG 时区偏移必须为 -168 至 +168 之间的数字（小时）"
			errIs := func(key string) func() bool {
				return func() bool { return f.chError.Get() == i18n.TForLang(w.appearance.resolvedLang.Get(), key) }
			}
			nameBad := errIs(nameErrKey)
			urlBad := errIs(urlErrKey)
			fusionBad := errIs(fusionErrKey)
			videoDelayBad := errIs(videoDelayErrKey)
			audioDelayBad := errIs(audioDelayErrKey)
			tvgShiftBad := errIs(tvgShiftErrKey)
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
						}).Error(func() string {
							if nameBad() {
								return f.chError.Get()
							}
							return ""
						})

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
								}).Error(func() string {
									if videoBad() {
										return f.chError.Get()
									}
									return ""
								})
								ui.Field(langNow("融合音频流地址 *"), func() {
									a.channelFormInput(f, f.chFusAudio, &a.chFusionAudioURL, &a.editChFusionAudio, staticStr("https://..."), audioBad, submit)
								}).Error(func() string {
									if audioBad() && !videoBad() {
										return f.chError.Get()
									}
									return ""
								})
								configFormFieldRow(w, func() {
									ui.Field(langNow("视频延迟 (ms)"), func() {
										a.channelFormInput(f, f.chVDelay, nil, &a.editChVideoDelay, staticStr("0"), videoDelayBad, submit)
									}).Error(func() string {
										if videoDelayBad() {
											return f.chError.Get()
										}
										return ""
									})
								}, func() {
									ui.Field(langNow("音频延迟 (ms)"), func() {
										a.channelFormInput(f, f.chADelay, nil, &a.editChAudioDelay, staticStr("0"), audioDelayBad, submit)
									}).Error(func() string {
										if audioDelayBad() {
											return f.chError.Get()
										}
										return ""
									})
								})
								return
							}
							label := langNow("频道链接 *")
							if !f.chEditIsFav.Peek() && a.editChOrigStalkerCmd != "" && a.editChOrigURL == "" {
								label = strings.TrimSuffix(label, " *")
							}
							ui.Field(label, func() {
								a.channelFormInput(f, f.chURL, &a.chFormURL, &a.editChURL, staticStr(""), urlBad, submit)
							}).Error(func() string {
								if urlBad() {
									return f.chError.Get()
								}
								return ""
							})
						})

						ui.Field(langNow("分组名称"), func() {
							a.channelFormInput(f, f.chGroup, &a.chFormGroup, &a.editChGroup, staticStr(""), staticBool(false), submit)
						})
						configFormFieldRow(w, func() {
							ui.Field("EPG ID (tvg-id)", func() {
								a.channelFormInput(f, f.chTvgID, &a.chFormTvgID, &a.editChTvgID, staticStr(""), staticBool(false), submit)
							})
						}, func() {
							ui.Field(langNow("EPG 名称 (tvg-name)"), func() {
								a.channelFormInput(f, f.chTvgName, &a.chFormTvgName, &a.editChTvgName, staticStr(""), staticBool(false), submit)
							})
						})
						ui.Field(langNow("EPG 时区偏移 (tvg-shift)"), func() {
							a.channelFormInput(f, f.chTvgShift, nil, &a.editChTvgShift,
								func() string {
									return i18n.IsolateDisplayLTR(w.appearance.resolvedLang.Peek(), "+8 / -1 / 0.5")
								}, tvgShiftBad, submit)
						}).Error(func() string {
							if tvgShiftBad() {
								return f.chError.Get()
							}
							return ""
						})
						ui.Field(langNow("台标链接 (tvg-logo)"), func() {
							ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
								ui.Column().Style(s.Grow(1), s.MinWidth(s.Px(0))).Children(func() {
									a.channelLogoFormInput(f, f.chLogo, &a.chFormLogo, &a.editChLogo, &a.editChLogoRev, staticStr(""), submit)
								})
								a.renderEditChannelLogoImportButton(w)
							})
						})
						configFormFieldRow(w, func() {
							ui.Field("User-Agent", func() {
								a.channelFormInput(f, f.chUA, &a.chFormUA, &a.editChUA, tr("可选"), staticBool(false), submit)
							})
						}, func() {
							ui.Field("Referer", func() {
								a.channelFormInput(f, f.chReferer, &a.chFormReferer, &a.editChReferer, tr("可选"), staticBool(false), submit)
							})
						})
						ui.Field(langNow("自定义请求头 (每行 Key: Value)"), func() {
							lobeTextArea(f.chHeaders, tr("每行一条 Key: Value"), 2, 4, staticBool(false), staticBool(false)).
								OnChange(func() { a.chSetString(f, f.chHeaders, &a.chFormHeaders, &a.editChHeaders) })
						})
						configFormFieldRow(w, func() {
							ui.Field(langNow("回看模式 (catchup)"), func() {
								lobeSelectOptions(f.chCatchup,
									func() []field.SelectOption {
										return catchupModeSelectOptions(string(w.appearance.resolvedLang.Peek()), f.chCatchup.Peek())
									}, 0, staticBool(false),
									func(string) { a.chSetString(f, f.chCatchup, &a.chFormCatchup, &a.editChCatchup) })
							})
						}, func() {
							ui.Field(langNow("回看模板 (catchup-source)"), func() {
								a.channelFormInput(f, f.chCatchupSource, &a.chFormCatchupSource, &a.editChCatchupSource, tr("可选"), staticBool(false), submit)
							})
						})
						configFormFieldRow(w, func() {
							ui.Field(langNow("HTTP 代理"), func() {
								a.channelFormInput(f, f.chHTTPProxy, &a.chFormHTTPProxy, &a.editChHTTPProxy, tr("可选"), staticBool(false), submit)
							})
						}, func() {
							ui.Field(langNow("SOCKS5 代理"), func() {
								a.channelFormInput(f, f.chSOCKS5Proxy, &a.chFormSOCKS5Proxy, &a.editChSOCKS5Proxy, tr("可选"), staticBool(false), submit)
							})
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
		Parent: scope.win,
		Title:  scope.pickerTitle,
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

// editChannelEditConfig returns the owning config, if the editor has one.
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
				// Show what is actually stored now, so the user can reopen the row and redo
				// the edit on top of the restored data rather than overwrite it.
				_ = a.reloadFavoritesFromStore()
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
			_ = a.reloadFavoritesFromStore()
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
		a.preserveRenamedChannelASR("", expected.Channel, updated)
		a.preserveRenamedChannelAudioTrack("", expected.Channel, updated)
		a.applyPlayerChannelEPGEdit("", expected.Channel, updated)
		preserveRenamedChannelCalibration(a.store, "", expected.Channel, updated)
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
	// With a dispatcher the hydration, deep clone, 3-way merge, normalize, marshal and CAS
	// retry loop all run on a worker; only the field capture above and the result below stay
	// on the UI thread (BUG-025).
	if a.runsModalWritesAsync() {
		a.saveEditedChannelAsync(cur, channelEditForm{
			name:   name,
			rawURL: rawURL,
			group:  group,
		})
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

	// 3-way field merge: preserve freshly refreshed fields the user didn't edit, and reject competing edits.
	mergeField := channelMergeField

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
		// Capture the stored URL before the fusion/URL merge rewrites it. A legacy fusion row
		// keeps its video only in KeyURL (KeyFusionVideo empty), so the fusion merge must
		// compare against the value the row actually held, not the URL the user just saved.
		prevURL := ch.URL()
		prevHeaders := ch[model.KeyHTTPHeader]
		hadStalker := hasStalkerRouteMetadata(ch) || hasStalkerRouteMetadata(orig)
		nameOK := mergeField(ch, model.KeyName, ch.Name(), a.editChOrigName, name, false)
		fusionOK, urlChanged := false, false
		if nameOK {
			fusionOK, urlChanged = mergeEditedFusionFields(ch, orig, prevURL, channelFusionEdit{
				submitted:  a.editChIsFusion,
				url:        rawURL,
				video:      a.editChFusionVideo,
				audio:      a.editChFusionAudio,
				videoDelay: a.editChVideoDelay,
				audioDelay: a.editChAudioDelay,
			})
		}
		ok := nameOK && fusionOK &&
			mergeField(ch, model.KeyGroupTitle, ch.Group(), a.editChOrigGroup, group, false) &&
			mergeField(ch, model.KeyTvgID, ch[model.KeyTvgID], a.editChOrigTvgID, a.editChTvgID, true) &&
			mergeField(ch, model.KeyTvgName, ch[model.KeyTvgName], orig[model.KeyTvgName], a.editChTvgName, true) &&
			mergeField(ch, model.KeyTvgShift, ch[model.KeyTvgShift], orig[model.KeyTvgShift], a.editChTvgShift, true) &&
			mergeField(ch, model.KeyTvgLogo, ch[model.KeyTvgLogo], a.editChOrigLogo, a.editChLogo, true) &&
			mergeField(ch, model.KeyHTTPUserAgent, ch[model.KeyHTTPUserAgent], orig[model.KeyHTTPUserAgent], a.editChUA, true) &&
			mergeField(ch, model.KeyHTTPReferrer, ch[model.KeyHTTPReferrer], orig[model.KeyHTTPReferrer], a.editChReferer, true) &&
			mergeField(ch, model.KeyHTTPHeader, ch[model.KeyHTTPHeader], orig[model.KeyHTTPHeader], a.editChHeaders, true) &&
			mergeField(ch, model.KeyCatchup, ch[model.KeyCatchup], orig[model.KeyCatchup], a.editChCatchup, true) &&
			mergeField(ch, model.KeyCatchupSource, ch[model.KeyCatchupSource], orig[model.KeyCatchupSource], a.editChCatchupSource, true) &&
			mergeField(ch, model.KeyHTTPProxy, ch[model.KeyHTTPProxy], orig[model.KeyHTTPProxy], a.editChHTTPProxy, true) &&
			mergeField(ch, model.KeySOCKS5Proxy, ch[model.KeySOCKS5Proxy], orig[model.KeySOCKS5Proxy], a.editChSOCKS5Proxy, true)
		if !ok {
			a.editChError = tr("目标频道在刷新后已变更，请关闭后重新编辑")
			return
		}
		if urlChanged && hadStalker {
			fallbackPortal := a.stalkerFallbackPortalForChannel(ch)
			if fallbackPortal == "" {
				fallbackPortal = a.stalkerFallbackPortalForChannel(orig)
			}
			clearStalkerRouteMetadataForReplacement(cp, ch, orig, fallbackPortal, prevHeaders, a.editChReferer, a.editChHeaders)
		}
		// The field merge can retain stream addresses from a newer snapshot.
		if !configAcceptsLocalChannelFiles(cp) && !remoteEditedChannelURLsValid(ch, orig) {
			a.editChError = tr("远程直播源不允许访问本地文件路径")
			return
		}
		if strings.TrimSpace(ch[model.KeyCatchupSource]) != "" && strings.TrimSpace(ch[model.KeyCatchup]) == "" {
			ch[model.KeyCatchup] = "default"
		}
		recordChannelEPGOverrides(ch, orig, a.editChTvgID, a.editChTvgShift)
		ch.RecomputeKey()
		cp.Channels[idx] = ch
		cp.CategoryList = model.MergeCategoriesPreservingExisting(cp.CategoryList, cp.Channels)
		cp.NormalizeDefaults()

		if a.store == nil {
			a.preserveRenamedChannelASR(cur.ID, cur.Channels[idx], ch)
			a.preserveRenamedChannelAudioTrack(cur.ID, cur.Channels[idx], ch)
			previous := cur.Channels[idx]
			cp.Selected = cur.Selected
			*cur = *cp
			a.bumpConfigRev(cur.ID)
			a.applyPlayerChannelEPGEdit(cur.ID, previous, ch)
			a.editChModalOpen = false
			prefix := tr("已更新频道「")
			a.setNotice(prefix+name+playerClosingQuote(prefix), false)
			return
		}
		prep, prepErr := store.PrepareConfigSaveNormalized(cp)
		if prepErr != nil {
			a.editChError = tr("保存失败：") + prepErr.Error()
			return
		}
		newRev, err := a.store.SavePreparedConfigCAS(prep, cur.Rev)
		if err == nil {
			a.preserveRenamedChannelASR(cur.ID, cur.Channels[idx], ch)
			a.preserveRenamedChannelAudioTrack(cur.ID, cur.Channels[idx], ch)
			preserveRenamedChannelCalibration(a.store, cur.ID, cur.Channels[idx], ch)
			previous := cur.Channels[idx]
			cp.Selected = cur.Selected
			cp.Rev = newRev
			*cur = *cp
			a.bumpConfigRev(cur.ID)
			a.applyPlayerChannelEPGEdit(cur.ID, previous, ch)
			a.editChModalOpen = false
			prefix := tr("已更新频道「")
			a.setNotice(prefix+name+playerClosingQuote(prefix), false)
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

// channelEditForm is the edited field triple the Edit Channel form submits, captured on the
// UI thread before any persistence work starts.
type channelEditForm struct {
	name   string
	rawURL string
	group  string
}

// channelEditSnapshot is everything the Edit Channel worker needs: the target identity, the
// values the modal loaded (baseline for the 3-way merge), the live memory revision the form
// was opened against, and every localized string its result reports. Nothing here is read
// from app state off the UI thread.
type channelEditSnapshot struct {
	cfgID    string
	editGen  uint64
	entryID  string
	selected bool

	origName          string
	origGroup         string
	origTvgID         string
	origLogo          string
	origStalkerPortal string
	origSnap          model.Channel
	newTvgID          string
	newTvgName        string
	newTvgShift       string
	newLogo           string
	newUA             string
	newReferer        string
	newHeaders        string
	newCatchup        string
	newCatchupSource  string
	newHTTPProxy      string
	newSOCKS5Proxy    string
	isFusion          bool
	fusionVideo       string
	fusionAudio       string
	videoDelay        string
	audioDelay        string

	msgs channelEditMessages
}

// channelEditMessages holds the pre-localized strings the Edit Channel worker and its
// completion report, so a language change while the save is writing cannot half-translate it.
type channelEditMessages struct {
	readFailed    string
	targetMissing string
	channelGone   string
	changedDuring string
	remoteLocal   string
	saveFailed    string
	busyRetry     string
	updatedPrefix string
}

// runChannelEditWrite reapplies the 3-way field merge against the persisted row and commits it
// with the same 4-attempt CAS retry the synchronous path uses, entirely off the UI thread. It
// returns the row it committed (nil when it only reloaded) plus the revision it observed, so
// the caller can publish both on the UI thread.
func runChannelEditWrite(st *store.Store, w channelEditSnapshot, form channelEditForm) (next *model.Config, observed *model.Config, err error) {
	cur, err := st.GetConfig(w.cfgID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, observed, fmt.Errorf("%s", w.msgs.targetMissing)
		}
		return nil, observed, fmt.Errorf("%s", w.msgs.readFailed)
	}
	cur.NormalizeDefaults()
	cur.Selected = w.selected
	mergeField := channelMergeField
	const maxAttempts = 4
	for attempt := 0; attempt < maxAttempts; attempt++ {
		cp := cloneConfig(cur)
		idx := -1
		for i, ch := range cp.Channels {
			if ch.EntryID() == w.entryID {
				idx = i
				break
			}
		}
		if idx < 0 {
			return nil, observed, fmt.Errorf("%s", w.msgs.channelGone)
		}
		ch := cp.Channels[idx]
		orig := w.origSnap
		// Capture the stored URL before the fusion/URL merge rewrites it. A legacy fusion row
		// keeps its video only in KeyURL (KeyFusionVideo empty), so the fusion merge must
		// compare against the value the row actually held, not the URL the user just saved.
		prevURL := ch.URL()
		prevHeaders := ch[model.KeyHTTPHeader]
		hadStalker := hasStalkerRouteMetadata(ch) || hasStalkerRouteMetadata(orig)
		nameOK := mergeField(ch, model.KeyName, ch.Name(), w.origName, form.name, false)
		fusionOK, urlChanged := false, false
		if nameOK {
			fusionOK, urlChanged = mergeEditedFusionFields(ch, orig, prevURL, channelFusionEdit{
				submitted:  w.isFusion,
				url:        form.rawURL,
				video:      w.fusionVideo,
				audio:      w.fusionAudio,
				videoDelay: w.videoDelay,
				audioDelay: w.audioDelay,
			})
		}
		ok := nameOK && fusionOK &&
			mergeField(ch, model.KeyGroupTitle, ch.Group(), w.origGroup, form.group, false) &&
			mergeField(ch, model.KeyTvgID, ch[model.KeyTvgID], w.origTvgID, w.newTvgID, true) &&
			mergeField(ch, model.KeyTvgName, ch[model.KeyTvgName], orig[model.KeyTvgName], w.newTvgName, true) &&
			mergeField(ch, model.KeyTvgShift, ch[model.KeyTvgShift], orig[model.KeyTvgShift], w.newTvgShift, true) &&
			mergeField(ch, model.KeyTvgLogo, ch[model.KeyTvgLogo], w.origLogo, w.newLogo, true) &&
			mergeField(ch, model.KeyHTTPUserAgent, ch[model.KeyHTTPUserAgent], orig[model.KeyHTTPUserAgent], w.newUA, true) &&
			mergeField(ch, model.KeyHTTPReferrer, ch[model.KeyHTTPReferrer], orig[model.KeyHTTPReferrer], w.newReferer, true) &&
			mergeField(ch, model.KeyHTTPHeader, ch[model.KeyHTTPHeader], orig[model.KeyHTTPHeader], w.newHeaders, true) &&
			mergeField(ch, model.KeyCatchup, ch[model.KeyCatchup], orig[model.KeyCatchup], w.newCatchup, true) &&
			mergeField(ch, model.KeyCatchupSource, ch[model.KeyCatchupSource], orig[model.KeyCatchupSource], w.newCatchupSource, true) &&
			mergeField(ch, model.KeyHTTPProxy, ch[model.KeyHTTPProxy], orig[model.KeyHTTPProxy], w.newHTTPProxy, true) &&
			mergeField(ch, model.KeySOCKS5Proxy, ch[model.KeySOCKS5Proxy], orig[model.KeySOCKS5Proxy], w.newSOCKS5Proxy, true)
		if !ok {
			return nil, observed, fmt.Errorf("%s", w.msgs.changedDuring)
		}
		if urlChanged && hadStalker {
			clearStalkerRouteMetadataForReplacement(cp, ch, orig, w.origStalkerPortal, prevHeaders, w.newReferer, w.newHeaders)
		}
		// The field merge can retain stream addresses from a newer snapshot.
		if !configAcceptsLocalChannelFiles(cp) && !remoteEditedChannelURLsValid(ch, orig) {
			return nil, observed, fmt.Errorf("%s", w.msgs.remoteLocal)
		}
		if strings.TrimSpace(ch[model.KeyCatchupSource]) != "" && strings.TrimSpace(ch[model.KeyCatchup]) == "" {
			ch[model.KeyCatchup] = "default"
		}
		recordChannelEPGOverrides(ch, orig, w.newTvgID, w.newTvgShift)
		ch.RecomputeKey()
		cp.Channels[idx] = ch
		cp.CategoryList = model.MergeCategoriesPreservingExisting(cp.CategoryList, cp.Channels)
		cp.NormalizeDefaults()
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
		cur = fresh
		observed = fresh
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

// mergeEditedFusionFields applies the Edit Channel 3-way merge to the fusion toggle, the
// fusion-only fields, and KeyURL, which on a fusion row is the same logical video stream. The
// synchronous and asynchronous save paths both call it so their behavior can never diverge.
//
// Fusion is classified with the same legacy-aware predicate the editor uses for both the loaded
// and the stored row, so a row that carries only KeyFusionAudio (or keeps its video only in
// KeyURL) is still fusion and saving it materializes the canonical is-fusion flag and both video
// copies instead of stripping them. The video is merged as ONE logical field: each stored copy
// is compared against its own loaded value, which tells a concurrent refresh's video apart from
// the submitted edit even when the two copies no longer agree.
//
// It also reports whether the edit changed the route's primary/video URL so callers clear
// Stalker portal resolution metadata only when the URL actually moved (not on a rename or
// other non-URL edit of an existing Stalker Fusion entry).
func mergeEditedFusionFields(ch, orig model.Channel, prevURL string, edit channelFusionEdit) (ok bool, urlChanged bool) {
	origFusion := channelEditFusionActive(orig)
	curFusion := channelEditFusionActive(ch)
	baseline := fusionVideoBaselineFor(orig, origFusion)

	// 3-way merge on the fusion toggle. Leaving the toggle as the modal loaded it keeps a
	// concurrent enable/disable in charge, exactly as the field merge keeps a concurrent
	// refresh for every other field; an explicit toggle transition wins.
	mergedFusion := curFusion
	switch {
	case origFusion && !edit.submitted:
		mergedFusion = false // explicit disable
	case !origFusion && edit.submitted:
		mergedFusion = true // explicit enable
	}

	submittedVideo := edit.video
	if !edit.submitted {
		// The submitted form had a single URL field, so that field carries the video the
		// user saw rather than the (possibly stale) fusion video input.
		submittedVideo = edit.url
	}

	if !mergedFusion {
		// Accepted disable (or a row that was never fusion): clear the fusion-only fields so
		// a stale paired stream never outlives the toggle.
		delete(ch, model.KeyIsFusion)
		delete(ch, model.KeyFusionVideo)
		delete(ch, model.KeyFusionAudio)
		delete(ch, model.KeyVideoDelay)
		delete(ch, model.KeyAudioDelay)

		if origFusion && !curFusion && edit.submitted {
			// A concurrent refresh disabled fusion while the modal still showed it on. The
			// fusion form's URL is the fusion video, not the plain link the refresh retained,
			// so a pure rename must leave the refreshed KeyURL alone instead of merging that
			// video into it. Editing any fusion-only field against a fusion arrangement that
			// no longer exists cannot be applied and is reported as a conflict.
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
	// The accepted merge leaves one logical video: a legacy audio-only fusion row becomes
	// canonical (is-fusion set, both copies filled) instead of losing its paired stream.
	ch[model.KeyIsFusion] = "1"
	ch[model.KeyURL] = acceptedVideo
	if acceptedVideo == "" {
		delete(ch, model.KeyFusionVideo)
	} else {
		ch[model.KeyFusionVideo] = acceptedVideo
	}
	fieldsOK := channelMergeField(ch, model.KeyFusionAudio, ch[model.KeyFusionAudio], orig[model.KeyFusionAudio], edit.audio, false) &&
		channelMergeField(ch, model.KeyVideoDelay, ch[model.KeyVideoDelay], orig[model.KeyVideoDelay], edit.videoDelay, true) &&
		channelMergeField(ch, model.KeyAudioDelay, ch[model.KeyAudioDelay], orig[model.KeyAudioDelay], edit.audioDelay, true)
	if !fieldsOK {
		return false, false
	}
	return true, strings.TrimSpace(submittedVideo) != baseline.effective
}

// resolveRefreshedFusionVideoPair extracts the single video from two freshly written fusion
// copies. A legacy refresh that omits KeyFusionVideo (or clears it while moving KeyURL) carries
// the video in KeyURL; an empty KeyURL defers to KeyFusionVideo; two distinct non-empty values
// are ambiguous and rejected.
func resolveRefreshedFusionVideoPair(curRawURL, curFusionVid string) (string, bool) {
	switch {
	case curRawURL == "" && curFusionVid == "":
		return "", false
	case curFusionVid == "":
		return curRawURL, true
	case curRawURL == "":
		return curFusionVid, true
	case curRawURL == curFusionVid:
		return curRawURL, true
	default:
		return "", false
	}
}

// mergeEditedFusionVideo resolves the video a concurrent refresh left in the stored row, then
// runs the standard 3-way merge against the video the modal submitted. When the modal loaded a
// fusion row, both stored copies are compared against their own loaded values: an untouched
// KeyURL can coexist with a refreshed fusion video (and the reverse), while two unrelated new
// values mean the refresh itself is ambiguous. When the modal loaded a plain row, there was no
// prior fusion video baseline: a still-plain row carries its video solely in KeyURL, while a
// concurrent fusion enable must present a coherent pair (matching copies or one empty).
func mergeEditedFusionVideo(orig fusionVideoBaseline, curFusion bool, curRawURL, curFusionVid, submittedVid string) (string, bool) {
	curRawURL = strings.TrimSpace(curRawURL)
	curFusionVid = strings.TrimSpace(curFusionVid)
	submittedVid = strings.TrimSpace(submittedVid)

	// Resolve the refresh's logical video first, from the copies that actually moved.
	var refreshedVid string
	switch {
	case !orig.origFusion && !curFusion:
		// Row was plain when loaded and is still plain (user explicitly enabled fusion).
		// Any leftover KeyFusionVideo on the plain stored row is stale and ignored.
		refreshedVid = curRawURL
	case !orig.origFusion && curFusion:
		// A concurrent refresh enabled fusion on a row the modal loaded as plain. Neither
		// stored copy inherits a prior fusion baseline, so conflicting non-empty URLs must
		// be rejected even when one happens to equal the old plain KeyURL.
		var ok bool
		refreshedVid, ok = resolveRefreshedFusionVideoPair(curRawURL, curFusionVid)
		if !ok {
			return "", false
		}
	default:
		urlChanged := curRawURL != orig.rawURL
		fusionVidChanged := curFusionVid != orig.fusionVid
		switch {
		case !urlChanged && !fusionVidChanged:
			refreshedVid = orig.effective
		case urlChanged && !fusionVidChanged:
			// Only KeyURL moved. A non-empty value is the refresh's new video; a cleared URL
			// defers to the fusion video the refresh left untouched.
			refreshedVid = curRawURL
			if refreshedVid == "" {
				refreshedVid = curFusionVid
			}
		case !urlChanged && fusionVidChanged:
			// KeyFusionVideo moved, or the refresh cleared it back to the legacy KeyURL-only
			// layout, in which case KeyURL carries the video.
			refreshedVid = curFusionVid
			if refreshedVid == "" {
				refreshedVid = curRawURL
			}
		default:
			// Both copies moved; resolve legacy/matching pairs and reject two distinct non-empty URLs.
			var ok bool
			refreshedVid, ok = resolveRefreshedFusionVideoPair(curRawURL, curFusionVid)
			if !ok {
				return "", false
			}
		}
	}

	// Standard 3-way merge between the loaded, refreshed and submitted videos.
	if submittedVid == orig.effective {
		return refreshedVid, true
	}
	if refreshedVid == orig.effective || refreshedVid == submittedVid {
		return submittedVid, true
	}
	return "", false
}

// saveEditedChannelAsync persists an Edit Channel submit off the UI thread (BUG-025): the
// SQLite read, the deep playlist clone, the 3-way merge, NormalizeDefaults, the JSON marshal
// and up to four CAS retries no longer run on the UI thread, and the write is registered with
// beginStoreWrite so shutdown waits for it. Its result is published back on the UI thread bound
// to the form generation that started it, so a save that outlives its modal can neither close
// nor freeze the editor the user reopened for another channel.
func (a *app) saveEditedChannelAsync(cur *model.Config, form channelEditForm) {
	lang := a.settings.language
	tr := func(key string) string { return i18n.T(lang, key) }
	w := channelEditSnapshot{
		cfgID:             cur.ID,
		editGen:           a.editChannelModalGen(),
		entryID:           a.editChEntryID,
		selected:          cur.Selected,
		origName:          a.editChOrigName,
		origGroup:         a.editChOrigGroup,
		origTvgID:         a.editChOrigTvgID,
		origLogo:          a.editChOrigLogo,
		origStalkerPortal: a.stalkerFallbackPortalForChannel(a.editChOrigSnap),
		origSnap:          a.editChOrigSnap.Clone(),
		newTvgID:          a.editChTvgID,
		newTvgName:        a.editChTvgName,
		newTvgShift:       a.editChTvgShift,
		newLogo:           a.editChLogo,
		newUA:             a.editChUA,
		newReferer:        a.editChReferer,
		newHeaders:        a.editChHeaders,
		newCatchup:        a.editChCatchup,
		newCatchupSource:  a.editChCatchupSource,
		newHTTPProxy:      a.editChHTTPProxy,
		newSOCKS5Proxy:    a.editChSOCKS5Proxy,
		isFusion:          a.editChIsFusion,
		fusionVideo:       a.editChFusionVideo,
		fusionAudio:       a.editChFusionAudio,
		videoDelay:        a.editChVideoDelay,
		audioDelay:        a.editChAudioDelay,
		msgs: channelEditMessages{
			readFailed:    tr("读取配置失败，请重试"),
			targetMissing: tr("目标配置不存在或已被删除"),
			channelGone:   tr("目标频道在刷新后已变更或被移除，请关闭后重新选择"),
			changedDuring: tr("目标频道在刷新后已变更，请关闭后重新编辑"),
			remoteLocal:   tr("远程直播源不允许访问本地文件路径"),
			saveFailed:    tr("保存失败："),
			busyRetry:     tr("目标配置正在被其他操作修改，请重试"),
			updatedPrefix: tr("已更新频道「"),
		},
	}
	if !a.beginModalWrite(modalWriteEditChannel, w.editGen) {
		return
	}
	a.editChError = ""
	st := a.store
	epoch := a.storeEpoch.Load()
	if !a.beginStoreWrite() {
		a.endModalWrite(modalWriteEditChannel, w.editGen)
		a.editChError = tr("应用正在退出")
		return
	}
	beforeWrite := a.testBeforeStoreWrite
	go func() {
		var next, observed *model.Config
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
			next, observed, err = runChannelEditWrite(st, w, form)
		}()
		a.dispatchUI(changeModal|changeCatalog|changeNotices, func() {
			a.endModalWrite(modalWriteEditChannel, w.editGen)
			formCurrent := a.editChModalOpen && a.editChCfgID == w.cfgID &&
				a.editChannelModalGen() == w.editGen
			if restoreRefused {
				a.modalStoreRestoreRefusal(lang, &a.editChError, formCurrent)
				return
			}
			if a.storeEpoch.Load() != epoch || a.storeRestorePending.Load() {
				return
			}
			target := a.findConfigByID(w.cfgID)
			// Publish the row the worker had to reread after a conflict even when the edit
			// itself failed: the caller's memory must never keep a revision SQLite moved past.
			if observed != nil && target != nil && observed.Rev > target.Rev {
				observed.Selected, observed.Seq = target.Selected, target.Seq
				*target = *observed
				a.markConfigChannelsLoaded(w.cfgID)
				a.bumpConfigRev(w.cfgID)
			}
			if err != nil {
				if !formCurrent {
					return
				}
				a.editChError = err.Error()
				return
			}
			if target != nil && next != nil && next.Rev >= target.Rev {
				if idx := findEntryIndex(next.Channels, w.entryID, false); idx >= 0 {
					a.preserveRenamedChannelASR(w.cfgID, w.origSnap, next.Channels[idx])
					a.preserveRenamedChannelAudioTrack(w.cfgID, w.origSnap, next.Channels[idx])
				}
				next.Selected, next.Seq = target.Selected, target.Seq
				*target = *next
				a.markConfigChannelsLoaded(w.cfgID)
				a.bumpConfigRev(w.cfgID)
				if idx := findEntryIndex(next.Channels, w.entryID, false); idx >= 0 {
					a.applyPlayerChannelEPGEdit(w.cfgID, w.origSnap, next.Channels[idx])
				}
			}
			if formCurrent {
				a.editChModalOpen = false
			}
			prefix := w.msgs.updatedPrefix
			a.setNotice(prefix+form.name+playerClosingQuote(prefix), false)
		})
	}()
}
