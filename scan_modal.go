package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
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

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/parser/m3u"
	"binggantv/internal/scan"
	"binggantv/internal/source"
	"binggantv/internal/store"
)

const defaultScanMaxCandidates = 2000

// scanStateMu serializes the scanner state the scan goroutine writes through a.dispatch
// (progress and completion) and the UI thread reads while rendering. When no dispatcher is
// wired, a.dispatch runs its closure inline, so those writes really happen on the scan
// goroutine and would otherwise race every render pass.
//
// a.scanResults is published copy-on-write: writers store a freshly allocated slice and
// never mutate a slice that was already published, so a snapshot may be iterated after the
// lock is released.
var scanStateMu sync.Mutex

// scanStateSnapshot is the render-time view of the scanner, taken under scanStateMu.
type scanStateSnapshot struct {
	running    bool
	cancelling bool
	err        string
	phase      scan.Phase
	total      int
	completed  int
	found      int
	results    []scan.Result
	saving     bool
	exporting  bool
}

func (a *app) snapshotScanState() scanStateSnapshot {
	var s scanStateSnapshot
	scanStateMu.Lock()
	s.running = a.scanRunning
	s.cancelling = scanCancelling[a]
	s.err = a.scanErr
	s.phase = a.scanPhase
	s.total = a.scanTotal
	s.completed = a.scanCompleted
	s.found = a.scanFound
	// Cap the published view: the scanner appends to the same backing array, so a capped
	// snapshot can never observe a row published after this frame (elements below len are
	// never mutated, and the writer keeps the spare capacity for amortized appends).
	s.results = a.scanResults[:len(a.scanResults):len(a.scanResults)]
	s.exporting = scanExporting[a]
	scanStateMu.Unlock()
	s.saving = a.isScanSaving()
	return s
}

// scanCancelling marks an in-window Stop whose scan.Run has not finished winding down yet.
// During that window a.scanRunning stays true, so the scanner still owns its progress and
// completion, but no buffered hit may be published and the result actions stay disabled
// until the final ordered results replace the partial slice. Guarded by scanStateMu.
var scanCancelling = map[*app]bool{}

// scanWorkerGen records the scanGen of a live startScanTool worker goroutine under
// scanStateMu so cancelScanRun enters cancelling only when a completion dispatch is
// guaranteed to arrive.
var scanWorkerGen = map[*app]uint64{}

// scanSeenIndexes maps each app to the candidate indexes already present in
// a.scanResults. It is guarded by scanStateMu and reset whenever a scan starts or ends.
// A per-hit linear scan of the result slice made publishing N reachable channels
// O(N²); a set lookup keeps every hit O(1).
var scanSeenIndexes = map[*app]map[int]struct{}{}

// scanProxyState tracks the scan modal's per-app proxy selector. When explicit
// is false, rtp:// and udp:// multicast/LAN templates automatically default to
// direct (no proxy) while other templates follow the global proxy; once the
// user explicitly picks an option in the scan modal, that choice is honored.
// Guarded by scanStateMu.
type scanProxyState struct {
	choice   string
	explicit bool
}

var scanProxyChoices = map[*app]scanProxyState{}

func isScanMulticastTemplate(tpl string) bool {
	s := strings.ToLower(strings.TrimSpace(tpl))
	return strings.HasPrefix(s, "rtp://") || strings.HasPrefix(s, "udp://")
}

func (a *app) scanEffectiveProxyChoice(tpl string) string {
	scanStateMu.Lock()
	st := scanProxyChoices[a]
	scanStateMu.Unlock()
	if st.explicit {
		return st.choice
	}
	if isScanMulticastTemplate(tpl) {
		return proxyChoiceDirect
	}
	return ""
}

func (a *app) setScanProxyChoice(choice string) {
	scanStateMu.Lock()
	scanProxyChoices[a] = scanProxyState{choice: choice, explicit: true}
	scanStateMu.Unlock()
}

func (a *app) resolveScanProxyPolicy(tpl string) (proxyURL string, disableSystemProxy bool, err error) {
	choice := a.scanEffectiveProxyChoice(tpl)
	if choice == proxyChoiceDirect {
		return "", true, nil
	}
	if choice == "" {
		proxyURL, err = a.resolveProxyURLForChannel(nil, nil)
		return proxyURL, !a.settings.useSystemHTTPProxy, err
	}
	resolvedID := a.resolveNamedProxyChoice(choice)
	if resolvedID == "" {
		proxyURL, err = a.resolveProxyURLForChannel(nil, nil)
		return proxyURL, !a.settings.useSystemHTTPProxy, err
	}
	proxyURL, err = a.resolveProxyURLForChannel(&model.Config{ProxyID: resolvedID}, nil)
	return proxyURL, true, err
}

// resetScanSeenLocked drops the dedup index. Callers hold scanStateMu.
func (a *app) resetScanSeenLocked() {
	delete(scanSeenIndexes, a)
}

// appendScanReachLocked publishes r once. New rows are appended to a.scanResults, whose
// spare capacity is kept for amortized O(1) appends; only growth reallocates (and copies),
// never each individual hit. Callers hold scanStateMu.
func (a *app) appendScanReachLocked(r scan.Result) {
	seen := scanSeenIndexes[a]
	if seen == nil {
		// Seed from rows a test or a previous writer already published, so a fresh map
		// cannot introduce a duplicate of an existing index.
		seen = make(map[int]struct{}, len(a.scanResults)+8)
		for i := range a.scanResults {
			seen[a.scanResults[i].Candidate.Index] = struct{}{}
		}
		scanSeenIndexes[a] = seen
	}
	if _, dup := seen[r.Candidate.Index]; dup {
		return
	}
	seen[r.Candidate.Index] = struct{}{}
	a.scanResults = append(a.scanResults, r)
}

// scanSnapshotCounters derives the found / failed / total triad from one snapshot. Both the
// progress line and the summary strip call it, so they always report the same numbers. found
// also counts published result rows, which keeps a fixture that only seeded results (no
// progress counters) reporting its rows instead of a misleading zero.
func scanSnapshotCounters(snap scanStateSnapshot) (found, failed, total int) {
	found = max(snap.found, len(snap.results))
	failed = max(0, snap.completed-found)
	total = snap.total
	return found, failed, total
}

// scanSummaryText renders the summary strip's three counters through the translated summary
// phrase. The dictionaries spell the failure and total counts as literal zeros, so those two
// counters are turned back into format verbs before formatting: every language keeps its
// wording while the numbers stay live.
func scanSummaryText(language string, found, failed, total int) string {
	tmpl := i18n.T(language, "成功: %d  失败: 0  共: 0")
	if strings.Count(tmpl, " 0") < 2 {
		return fmt.Sprintf("%d / %d / %d", found, failed, total)
	}
	tmpl = strings.Replace(tmpl, " 0", " %d", 2)
	return fmt.Sprintf(tmpl, found, failed, total)
}

// scanResultPresentation belongs to a scan view. Published results form an
// immutable prefix until the next run or the final ordered result replaces it,
// so update only walks rows appended since the previous publication.
type scanResultPresentation struct {
	first     *scan.Result
	count     int
	hasAudio  bool
	maxHeight int
}

func (p *scanResultPresentation) update(results []scan.Result) {
	var first *scan.Result
	if len(results) != 0 {
		first = &results[0]
	}
	if first != p.first || len(results) < p.count {
		*p = scanResultPresentation{first: first}
	}
	for _, r := range results[p.count:] {
		p.hasAudio = p.hasAudio || strings.TrimSpace(r.Meta.AudioLayout) != ""
		p.maxHeight = max(p.maxHeight, r.Meta.Height)
	}
	p.count = len(results)
}

func (a *app) setScanErr(msg string) {
	scanStateMu.Lock()
	a.scanErr = msg
	scanStateMu.Unlock()
	a.publishUI(changeScan)
}

// scanTemplateErrorText renders a template or candidate-cap failure with the scanner's
// own 「备扫链接格式有误」 wording plus a localized reason (APTV Ch. 5.9.1). The inner
// scan.ExpansionError text is English and never shown to the user.
func scanTemplateErrorText(language string, err error) string {
	base := i18n.T(language, "备扫链接格式有误")
	separator := localeColon(language)
	var exp *scan.ExpansionError
	if !errors.As(err, &exp) {
		return base + separator + err.Error()
	}
	var reason string
	switch exp.Kind {
	case scan.ExpansionTooManyCandidates:
		reason = fmt.Sprintf(i18n.T(language, "候选地址数量超过上限（%d）"), exp.Limit)
	case scan.ExpansionByteLimit:
		reason = fmt.Sprintf(i18n.T(language, "展开后的链接总长度超过上限（%d 字节）"), exp.Limit)
	case scan.ExpansionDescendingRange:
		reason = i18n.T(language, "扫描区间的起止顺序有误")
	default:
		reason = i18n.T(language, "请填写包含区间如 (0-9) 或 (0-f) 的备扫链接模板")
	}
	return base + separator + reason
}

func formatScanRunError(language string, err error) string {
	if err == nil {
		return ""
	}
	var exp *scan.ExpansionError
	if errors.As(err, &exp) {
		return scanTemplateErrorText(language, err)
	}
	var cfgErr *scan.ConfigurationError
	if errors.As(err, &cfgErr) {
		detail := strings.TrimSpace(cfgErr.Detail)
		if cfgErr.Reason == scan.ConfigurationReasonInvalidProxy || cfgErr.Reason == "" {
			if rest, ok := strings.CutPrefix(detail, "proxy routing is not supported for "); ok {
				scheme := strings.TrimSpace(strings.TrimSuffix(rest, " scan streams"))
				if scheme != "" {
					return i18n.T(language, "代理配置错误：") + i18n.T(language, "不支持的播放地址协议") + " (" + scheme + "://)"
				}
				return i18n.T(language, "代理配置错误：") + i18n.T(language, "不支持的播放地址协议")
			}
			if rest, ok := strings.CutPrefix(detail, "invalid scan proxy:"); ok {
				reason := strings.TrimSpace(rest)
				if reason != "" {
					return i18n.T(language, "代理配置无效：") + reason
				}
				return i18n.T(language, "代理配置无效")
			}
			if cfgErr.Reason == scan.ConfigurationReasonInvalidProxy {
				if detail != "" {
					return i18n.T(language, "代理配置错误：") + detail
				}
				return i18n.T(language, "代理配置无效")
			}
		}
		if cfgErr.Reason == scan.ConfigurationReasonInvalidUserAgent || strings.HasPrefix(detail, "invalid scan user agent:") {
			if rest, ok := strings.CutPrefix(detail, "invalid scan user agent:"); ok {
				reason := strings.TrimSpace(rest)
				if reason != "" {
					return "User-Agent " + i18n.T(language, "表达式错误：") + reason
				}
			}
			if detail == "invalid User-Agent for media probe" {
				return i18n.T(language, "User-Agent 不能包含控制字符")
			}
			if detail != "" {
				return "User-Agent" + localeColon(language) + detail
			}
		}
	}
	return err.Error()
}

// bumpScanWinGen starts a new window lifetime. Open requests for the existing
// scanner only bring it forward, so its callbacks still belong to that window.
func (a *app) bumpScanWinGen() {
	scanStateMu.Lock()
	if !a.scanModalOpen {
		a.scanWinGen++
	}
	scanStateMu.Unlock()
}

func (a *app) scanWinGeneration() uint64 {
	scanStateMu.Lock()
	gen := a.scanWinGen
	scanStateMu.Unlock()
	return gen
}

// Scan save ownership: each save claims a token, and only the save still holding that token
// may clear the busy flag. An older save that completes after a newer one started therefore
// cannot clear the newer save's busy state (and re-enable its buttons mid-write).
var (
	scanSavingMu    sync.Mutex
	scanSaveTokens  = map[*app]uint64{}
	scanSaveCounter uint64
)

// beginScanSave claims the app's save slot and returns its token. A busy or
// shutting-down app rejects new saves.
func (a *app) beginScanSave() uint64 {
	scanSavingMu.Lock()
	defer scanSavingMu.Unlock()
	if scanSaveTokens[a] != 0 || a.isShuttingDown() {
		return 0
	}
	scanSaveCounter++
	scanSaveTokens[a] = scanSaveCounter
	return scanSaveCounter
}

// endScanSave releases the save slot only while token still owns it; a stale completion is
// ignored.
func (a *app) endScanSave(token uint64) {
	if token == 0 {
		return
	}
	scanSavingMu.Lock()
	if scanSaveTokens[a] == token {
		delete(scanSaveTokens, a)
	}
	scanSavingMu.Unlock()
}

func (a *app) isScanSaving() bool {
	scanSavingMu.Lock()
	v := scanSaveTokens[a] != 0
	scanSavingMu.Unlock()
	return v
}

// isCurrentScanSave reports whether token still owns the app's save slot. Completion effects
// (closing the scanner, reporting an error) belong only to that save.
func (a *app) isCurrentScanSave(token uint64) bool {
	if token == 0 {
		return false
	}
	scanSavingMu.Lock()
	current := scanSaveTokens[a]
	scanSavingMu.Unlock()
	return current == token
}

// resetScanSave abandons the save slot during app shutdown.
func (a *app) resetScanSave() {
	scanSavingMu.Lock()
	delete(scanSaveTokens, a)
	scanSavingMu.Unlock()
}

// dispatchScanSaveCompletion keeps the slot owned until the UI callback runs
// or the window manager confirms that it was dropped.
func (a *app) dispatchScanSaveCompletion(token uint64, fn func()) {
	if a.isShuttingDown() {
		a.endScanSave(token)
		return
	}
	complete := func() {
		if a.isShuttingDown() {
			a.endScanSave(token)
			return
		}
		fn()
		a.publishUI(changeScan)
	}
	a.dispatchMu.RLock()
	dispatchSync := a.dispatchSyncFn
	a.dispatchMu.RUnlock()
	if dispatchSync == nil {
		a.dispatch(complete)
		return
	}
	if !dispatchSync(complete) {
		a.endScanSave(token)
	}
}

func (a *app) stopScanTool() {
	a.cancelScanRun(true)
}

// cancelScanRun stops the scan tool. A close (closing == true) retires the window's
// generation and drops the run immediately. An in-window Stop keeps the run current until
// scan.Run returns its final ordered results: the scanner stays busy, late progress ticks
// stop repainting, and the completion dispatch still reports every buffered hit plus the
// cancellation notice. Repeated Stops are no-ops, so a second Escape cannot close the window
// while the run is still winding down.
func (a *app) cancelScanRun(closing bool) {
	scanStateMu.Lock()
	if !closing && scanCancelling[a] {
		scanStateMu.Unlock()
		return
	}
	cancel := a.scanCancel
	a.scanCancel = nil
	hasWorker := scanWorkerGen[a] != 0 && scanWorkerGen[a] == a.scanGen
	if !closing && cancel != nil && hasWorker {
		// scan.Run owns the final results and the completion dispatch; keep it running so
		// hits still unflushed from the 80ms batch are published by that final slice instead
		// of being dropped here.
		scanCancelling[a] = true
		scanStateMu.Unlock()
		cancel()
		a.setWindowProgress(winScopeScan, 0, mygo.ProgressNone)
		a.publishUI(changeScan)
		return
	}
	a.scanRunning = false
	if a.scanPhase == scan.PhaseRunning {
		a.scanPhase = scan.PhaseCancelled
	}
	delete(scanCancelling, a)
	delete(scanWorkerGen, a)
	a.resetScanSeenLocked()
	if closing {
		// Scan and save callbacks no longer own this window. A save keeps its slot
		// until the write finishes.
		a.scanWinGen++
	}
	scanStateMu.Unlock()
	if cancel != nil {
		cancel()
		a.setWindowProgress(winScopeScan, 0, mygo.ProgressNone)
	}
	a.publishUI(changeScan)
}

func (a *app) startScanTool() {
	scanStateMu.Lock()
	running := a.scanRunning
	scanStateMu.Unlock()
	if running || a.isScanSaving() {
		return
	}
	tpl := strings.TrimSpace(a.scanTemplate)
	if tpl == "" {
		a.setScanErr(i18n.T(a.settings.language, "请填写包含区间如 (0-9) 或 (0-f) 的备扫链接模板"))
		return
	}
	// APTV Ch. 5.9.1: an invalid template or a candidate cap breach is reported as the
	// scan tool's own 「备扫链接格式有误」 message before any probing starts, instead of
	// surfacing scan.Run's English expansion error after a round trip.
	if _, err := scan.CountCandidates(tpl, defaultScanMaxCandidates); err != nil {
		a.setScanErr(scanTemplateErrorText(a.settings.language, err))
		return
	}
	// The scan owns its probe client. Leaving cfg.Client nil lets scan.Run build
	// the managed probe client (no retry wrapper, MaxIdleConnsPerHost sized to the
	// worker count, proxy policy from ProxyURL/DisableSystemProxy); passing the
	// app-wide retrying client made every candidate probe retry and share a
	// 2-per-host pool. Only a test-injected client is forwarded, with the scan's
	// per-probe timeout applied.
	var scanClient *http.Client
	if a.httpClient != nil && a.httpClient != a.managedHTTPClient {
		cp := *a.httpClient
		scanClient = &cp
	}
	mode := scan.ModeHTTP
	if a.scanMode == 1 {
		mode = scan.ModeEnhanced
	}
	conc := int(a.scanConcurrency)
	if conc < 1 {
		conc = 8
	}
	if conc > 99 {
		conc = 99
	}
	toSec := int(a.scanTimeout)
	if toSec < 1 {
		toSec = 5
	}
	if toSec > 99 {
		toSec = 99
	}

	timeout := time.Duration(toSec) * time.Second
	if scanClient != nil {
		scanClient.Timeout = timeout
	}

	scanUA := strings.TrimSpace(a.scanCustomUA)
	hdrs := source.ParseCustomHeaders(a.settings.customHTTPHeaders)
	rawUA := scanUA
	if rawUA == "" {
		rawUA = strings.TrimSpace(a.settings.customUserAgent)
	}
	if scanUA == "" && rawUA == defaultPlatformUserAgent() {
		rawUA = ""
	}
	if scanUA != "" {
		for k := range hdrs {
			if strings.EqualFold(k, "User-Agent") {
				delete(hdrs, k)
			}
		}
	}

	scanProxyURL, disableSystemProxy, proxyErr := a.resolveScanProxyPolicy(tpl)
	if proxyErr != nil {
		a.setScanErr(proxyErr.Error())
		return
	}
	ctx, cancel := context.WithCancel(a.baseContext())
	myWinGen := a.scanWinGeneration()
	scanStateMu.Lock()
	a.scanRunUA, a.scanRunUACaptured = scanUA, true
	a.scanGen++
	myGen := a.scanGen
	a.scanCancel = cancel
	a.scanRunning = true
	scanWorkerGen[a] = myGen
	delete(scanCancelling, a)
	a.scanPhase = scan.PhaseRunning
	a.scanTotal = 0
	a.scanCompleted = 0
	a.scanFound = 0
	a.scanResults = nil
	a.resetScanSeenLocked()
	a.scanErr = ""
	scanStateMu.Unlock()

	cfg := scan.Config{
		Template:           tpl,
		Mode:               mode,
		Concurrency:        conc,
		Timeout:            timeout,
		MaxCandidates:      defaultScanMaxCandidates,
		UserAgent:          rawUA,
		Headers:            hdrs,
		ProxyURL:           scanProxyURL,
		DisableSystemProxy: disableSystemProxy,
		RTSPOverTCP:        a.settings.rtspOverTCP,
		Client:             scanClient,
	}
	// Resolve every localized completion string on the UI thread: the goroutine below (and
	// a dispatch that runs inline when no dispatcher is wired) must never read a.settings.
	lang := a.settings.language
	cancelledNotice := i18n.T(lang, "已取消扫描，保留 %d 个可用频道")
	completedNotice := i18n.T(lang, "扫描完成，共发现 %d 个可用频道")
	// Progress and completion only change the scanner surface: the dedicated scan window
	// when one is wired, otherwise the fallback modal rendered inside the main window.
	// Player / Settings / Browser / Quick Play do not repaint on scan ticks: they do not
	// subscribe to changeScan.
	// Dock and launcher progress outlives the window on macOS and Linux.
	// Clear it before the scanner's OnClosed handler removes the native window.
	var offClose func()
	if value, ok := windowManagers.Load(a); ok {
		for _, win := range value.(*windowManager).windowsForScope(winScopeScan) {
			if win != nil {
				offClose = win.OnClose(func(*mygo.CloseEvent) {
					scanStateMu.Lock()
					active := a.scanGen == myGen && a.scanRunning
					scanStateMu.Unlock()
					if active {
						a.setWindowProgress(winScopeScan, 0, mygo.ProgressNone)
					}
				})
			}
		}
	}
	a.setWindowProgress(winScopeScan, 0, mygo.ProgressIndeterminate)

	done := a.trackSubprocessWorker()
	go func() {
		defer done()
		var lastDispatch time.Time
		var lastTotal int
		var batchMu sync.Mutex
		var hits []scan.Result
		var latest scan.Progress
		var queued bool
		var timer *time.Timer
		var finished bool
		flush := func() {
			batchMu.Lock()
			if finished {
				batchMu.Unlock()
				return
			}
			lastDispatch = time.Now()
			batchMu.Unlock()
			a.dispatchUI(changeScan, func() {
				batchMu.Lock()
				snap, batch := latest, hits
				hits = nil
				queued = false
				batchMu.Unlock()
				scanStateMu.Lock()
				// During cancellation scan.Run still owns scanRunning and the final sorted
				// results; a late batch must not republish hits or reset the taskbar/Dock
				// progress cancelScanRun just cleared.
				if a.scanGen != myGen || !a.scanRunning || scanCancelling[a] {
					scanStateMu.Unlock()
					return
				}
				a.scanPhase = snap.Phase
				a.scanTotal = snap.Total
				a.scanCompleted = snap.Completed
				a.scanFound = snap.Found
				for _, hit := range batch {
					a.appendScanReachLocked(hit)
				}
				scanStateMu.Unlock()
				if snap.Total > 0 {
					a.setWindowProgress(winScopeScan, float64(snap.Completed)/float64(snap.Total), mygo.ProgressNormal)
				} else {
					a.setWindowProgress(winScopeScan, 0, mygo.ProgressIndeterminate)
				}
			})
		}
		results, phase, runErr := scan.Run(ctx, cfg, func(p scan.Progress) {
			lastTotal = p.Total
			batchMu.Lock()
			defer batchMu.Unlock()
			if p.Latest != nil && p.Latest.Reachable {
				hits = append(hits, *p.Latest)
			}
			p.Latest = nil
			latest = p
			if queued {
				return
			}
			queued = true
			timer = time.AfterFunc(max(0, 80*time.Millisecond-time.Since(lastDispatch)), flush)
		})
		batchMu.Lock()
		finished = true
		if timer != nil {
			timer.Stop()
		}
		batchMu.Unlock()

		cancel()

		reachable := make([]scan.Result, 0, len(results))
		for _, r := range results {
			if r.Reachable {
				reachable = append(reachable, r)
			}
		}
		a.dispatchUI(changeScan, func() {
			if offClose != nil {
				offClose()
			}
			notice := ""
			scanStateMu.Lock()
			// The run may have been stopped in-window, which keeps it current until this
			// dispatch lands; only that run may clear the cancelling flag, a newer run owns
			// its own entry.
			if a.scanGen == myGen {
				delete(scanCancelling, a)
				if scanWorkerGen[a] == myGen {
					delete(scanWorkerGen, a)
				}
			}
			// Closing the scanner retires its generation before clearing scanModalOpen.
			// Compare under the lock so headless dispatch can also complete inline.
			if a.scanGen != myGen || a.scanWinGen != myWinGen {
				scanStateMu.Unlock()
				return
			}
			a.scanCancel = nil
			a.scanRunning = false
			a.scanPhase = phase
			a.scanTotal = lastTotal
			a.scanCompleted = len(results)
			a.scanFound = len(reachable)
			a.resetScanSeenLocked()
			a.scanResults = reachable
			if runErr != nil {
				a.scanErr = formatScanRunError(lang, runErr)
				scanStateMu.Unlock()
				a.setWindowProgress(winScopeScan, 0, mygo.ProgressNone)
				return
			}
			if phase == scan.PhaseCancelled {
				notice = fmt.Sprintf(cancelledNotice, len(reachable))
			} else {
				notice = fmt.Sprintf(completedNotice, len(reachable))
			}
			scanStateMu.Unlock()
			a.setWindowProgress(winScopeScan, 0, mygo.ProgressNone)
			a.setNotice(notice, false)
		})
	}()
	a.publishUI(changeScan)
}

func (a *app) scanFallbackUserAgent() string {
	scanStateMu.Lock()
	ua, captured := a.scanRunUA, a.scanRunUACaptured
	scanStateMu.Unlock()
	if captured {
		return ua
	}
	return strings.TrimSpace(a.scanCustomUA)
}

func (a *app) scanResultChannel(r scan.Result) model.Channel {
	ch := model.Channel{
		model.KeyName:       r.Candidate.Name,
		model.KeyURL:        r.Candidate.URL,
		model.KeyGroupTitle: i18n.T(a.settings.language, "扫源结果"),
	}
	ua := strings.TrimSpace(r.UserAgent)
	if ua == "" {
		ua = a.scanFallbackUserAgent()
	}
	if ua != "" {
		ch[model.KeyHTTPUserAgent] = ua
	}
	ch.EnsureKey()
	return ch
}

func (a *app) scanResultChannels(minHeight int) []model.Channel {
	scanStateMu.Lock()
	results := slices.Clone(a.scanResults)
	scanStateMu.Unlock()
	channels := scan.ResultsToChannels(results, i18n.T(a.settings.language, "扫源结果"), minHeight)
	if fallbackUA := a.scanFallbackUserAgent(); fallbackUA != "" {
		for _, ch := range channels {
			if strings.TrimSpace(ch[model.KeyHTTPUserAgent]) == "" {
				ch[model.KeyHTTPUserAgent] = fallbackUA
			}
		}
	}
	return channels
}

func commonChannelUserAgent(channels []model.Channel) string {
	common := ""
	for _, ch := range channels {
		ua := strings.TrimSpace(ch[model.KeyHTTPUserAgent])
		if ua == "" {
			return ""
		}
		if common == "" {
			common = ua
		} else if common != ua {
			return ""
		}
	}
	return common
}

func (a *app) buildScanExportM3U() (string, bool) {
	channels := a.scanResultChannels(0)
	if len(channels) == 0 {
		return "", false
	}
	return m3u.ExportM3U(&model.PlaylistResult{Channels: channels}), true
}

func (a *app) saveScanResultsAsConfig(minHeight int, label string) {
	// Resolve every localized string before any goroutine starts: completions may run inline
	// on the save goroutine when no dispatcher is wired, and must never read a.settings.
	noMatchesMsg := i18n.T(a.settings.language, "没有符合条件（%s）的可用频道")
	titleTemplate := i18n.T(a.settings.language, "扫源结果 (%s · %s)")
	prepareErrPrefix := i18n.T(a.settings.language, "准备配置失败：")
	savedTemplate := i18n.T(a.settings.language, "已添加配置「%s」（%d 个频道）")
	saveErrPrefix := i18n.T(a.settings.language, "保存配置失败：")

	token := a.beginScanSave()
	if token == 0 {
		return
	}
	// The save slot is busy until its completion publishes again: reflect it now so
	// the action buttons and the modal header disable at once.
	a.publishUI(changeScan)
	channels := a.scanResultChannels(minHeight)
	if len(channels) == 0 {
		a.endScanSave(token)
		a.setScanErr(fmt.Sprintf(noMatchesMsg, label))
		return
	}
	var headers map[string]string
	if ua := commonChannelUserAgent(channels); ua != "" {
		headers = map[string]string{"User-Agent": ua}
	}
	title := fmt.Sprintf(titleTemplate, label, time.Now().Format("01-02 15:04"))
	cfg := &model.Config{
		ID:           store.NewID("cfg"),
		Title:        title,
		Type:         model.ConfigTypeLocal,
		Channels:     channels,
		CategoryList: model.ExtractCategories(channels),
		Headers:      headers,
		Seq:          a.nextConfigSeq(),
		Selected:     false,
	}
	cfg.NormalizeDefaults()
	prepared, err := store.PrepareConfigSaveNormalized(cfg)
	if err != nil {
		a.endScanSave(token)
		a.setScanErr(prepareErrPrefix + err.Error())
		return
	}
	myWinGen := a.scanWinGeneration()
	dispatchCompletion := func(fn func()) {
		a.dispatchScanSaveCompletion(token, func() {
			// A restore can discard the config commit's UI effects. The save slot
			// still needs to be released even when neither completion handler runs.
			defer a.endScanSave(token)
			fn()
		})
	}
	a.commitPreparedNewConfigAndDispatch(prepared, nil, dispatchCompletion, func(saved *model.Config) {
		// Only the save that still owns the slot, for the scanner the user is still looking
		// at, may close the window or report success. Stop (or a reopened scanner) invalidates
		// the generation without releasing this save's ownership.
		owned := a.isCurrentScanSave(token)
		// Publish after the slot is released so the projection sees saving=false.
		defer a.publishUI(changeScan)
		defer a.endScanSave(token)
		if !owned || a.scanWinGeneration() != myWinGen {
			return
		}
		a.stopScanTool()
		a.scanModalOpen = false
		a.closeScanWindow()
		a.setNotice(fmt.Sprintf(savedTemplate, saved.DisplayTitle(), saved.ChannelCount), false)
	}, func(saveErr error) {
		owned := a.isCurrentScanSave(token)
		defer a.publishUI(changeScan)
		defer a.endScanSave(token)
		if !owned || a.scanWinGeneration() != myWinGen {
			return
		}
		a.setScanErr(saveErrPrefix + saveErr.Error())
	})
}

// writeFileAtomic writes data to a temp file in the same directory, syncs it,
// and renames it into place so partial/failed writes never truncate an existing file.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	ownerOnly := perm&0o077 == 0
	var tmp *os.File
	var err error
	if ownerOnly {
		tmp, err = store.CreatePrivateExportTemp(dir)
	} else {
		tmp, err = os.CreateTemp(dir, ".kankan-export-*.tmp")
	}
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = os.Remove(tmpPath)
	}
	// The Windows staging handle blocks other data opens until we close it.
	// Set the protected DACL before writing any credentials or publishing the file.
	if ownerOnly {
		if err := store.RestrictFileToCurrentUser(tmpPath); err != nil {
			_ = tmp.Close()
			cleanup()
			return err
		}
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := store.PublishExportFile(tmpPath, path); err != nil {
		cleanup()
		return err
	}
	return nil
}

// scanExporting tracks open save dialogs and pending export writes under scanStateMu.
var scanExporting = map[*app]bool{}

func (a *app) beginScanExport() bool {
	scanStateMu.Lock()
	defer scanStateMu.Unlock()
	if scanExporting[a] || a.isShuttingDown() {
		return false
	}
	scanExporting[a] = true
	return true
}

func (a *app) endScanExport() {
	scanStateMu.Lock()
	delete(scanExporting, a)
	scanStateMu.Unlock()
}

func (a *app) exportScanResultsM3UAsync() {
	if !a.beginScanExport() {
		return
	}
	content, ok := a.buildScanExportM3U()
	if !ok {
		a.endScanExport()
		a.setScanErr(a.locText("暂无可导出的扫描结果"))
		return
	}
	// Resolve every localized string and the dialog function on the UI thread before the
	// worker starts: a language change while the save dialog is up must not race the worker's
	// reads of a.settings, and the dialog keeps the title it opened with.
	win := a.mainWindow()
	if wm, ok := windowManagers.Load(a); ok {
		for _, scanWin := range wm.(*windowManager).windowsForScope(winScopeScan) {
			if scanWin != nil && !scanWin.IsDestroyed() {
				win = scanWin
				break
			}
		}
	}
	gen := a.scanWinGeneration()
	title := a.locText("导出扫源结果 M3U")
	defaultPath := a.locText("扫源结果.m3u")
	filterName := a.locText("M3U 播放列表")
	exportErrPrefix := a.locText("导出失败：")
	exportOKTemplate := a.locText("已导出扫源结果到 %s")
	save := mygo.Dialog.Save
	if a.testSaveM3UDialog != nil {
		save = a.testSaveM3UDialog
	}
	a.publishUI(changeScan)
	go func() {
		var complete func()
		defer func() {
			// Release before repainting so cancellation also re-enables the button.
			a.endScanExport()
			if a.isShuttingDown() {
				return
			}
			a.dispatchUI(changeScan, func() {
				if complete != nil {
					complete()
				}
			})
		}()
		outPath, err := save(mygo.SaveDialogOptions{
			Parent:      win,
			Title:       title,
			DefaultPath: defaultSaveDialogPath(defaultPath),
			Filters:     []mygo.FileFilter{{Name: filterName, Extensions: []string{"m3u"}}},
		})
		if err != nil {
			complete = func() {
				if a.scanWinGeneration() == gen {
					a.setScanErr(exportErrPrefix + err.Error())
				}
			}
			return
		}
		if strings.TrimSpace(outPath) == "" {
			return
		}
		writeErr := writeFileAtomic(outPath, []byte(content), 0o600)
		complete = func() {
			if writeErr != nil {
				a.setNotice(exportErrPrefix+writeErr.Error(), true)
				return
			}
			a.setNotice(fmt.Sprintf(exportOKTemplate, outPath), false)
		}
	}()
}

// scanWindowView renders the independent APTV-style Scanner window (900x600).
func (a *app) scanWindowView() {
	a.mountWindowUI(windowScan, a.mountScan)()
}

func (a *app) mountScan(w *windowSignals) {
	c := ui.Current()
	applyAPTVTheme(w, false)
	a.mountScanSignals(w)
	c.Root().Style(theme.Style(func(tk *theme.Tokens) s.Attr {
		return s.Background(tk.BgLayout)
	}))
	// A fresh Escape stops a running scan or closes the idle window.
	ui.Shortcut(0, ui.KeyEscape, func() {
		if ui.Current().ShortcutRepeated() {
			return
		}
		if a.isScanSaving() {
			return
		}
		scanStateMu.Lock()
		running := a.scanRunning
		scanStateMu.Unlock()
		if running {
			a.cancelScanRun(false)
			return
		}
		a.stopScanTool()
		a.scanModalOpen = false
		a.closeScanWindow()
	})
	ui.Column().Key("scan-win-root").Style(
		s.Width(s.Fill),
		s.Height(s.Fill),
		s.Padding(18, 22, 18, 22),
		s.Gap(12),
	).Children(func() {
		a.renderScanToolBody(w, true)
	})
	a.mountToastFor(w)
}

// mountScanSignals allocates the scanner's window-local signals, seeds them from
// the canonical scanner state, and projects that state while the window is
// visible. Progress counters are separate signals from the append-only result
// slice, whose snapshot keeps its capped length so a scan burst shares the
// prefix instead of copying it.
func (a *app) mountScanSignals(w *windowSignals) *scanSignals {
	sc := &w.scan
	if sc.results != nil {
		return sc
	}
	snap := a.snapshotScanState()
	sc.mode = ui.NewSignal(a.scanMode)
	sc.total = ui.NewSignal(snap.total)
	sc.completed = ui.NewSignal(snap.completed)
	sc.found = ui.NewSignal(snap.found)
	sc.concurrency = ui.NewSignal(a.scanConcurrency)
	sc.timeout = ui.NewSignal(a.scanTimeout)
	sc.template = ui.NewSignal(a.scanTemplate)
	sc.customUA = ui.NewSignal(a.scanCustomUA)
	sc.err = ui.NewSignal(snap.err)
	sc.advancedOpen = ui.NewSignal(a.scanAdvancedOpen)
	sc.running = ui.NewSignal(snap.running)
	sc.cancelling = ui.NewSignal(snap.cancelling)
	sc.saving = ui.NewSignal(snap.saving)
	sc.exporting = ui.NewSignal(snap.exporting)
	sc.phase = ui.NewSignal(snap.phase)
	sc.results = ui.NewSignalFunc(snap.results, sameScanResults)
	// The number inputs commit only on Enter/blur, so an unrelated scan
	// publication must not reset text the user is still typing: project those
	// two fields only when the canonical value actually changed.
	lastConc, lastTimeout := a.scanConcurrency, a.scanTimeout
	a.watchWindowUI(w, changeScan|changeSettings, func() {
		a.projectScanSignals(w)
		if a.scanConcurrency != lastConc {
			lastConc = a.scanConcurrency
			sc.concurrency.Set(a.scanConcurrency)
		}
		if a.scanTimeout != lastTimeout {
			lastTimeout = a.scanTimeout
			sc.timeout.Set(a.scanTimeout)
		}
	})
	return sc
}

// sameScanResults compares two result snapshots by membership identity: the
// scanner publishes an immutable prefix that only grows in place, so equal
// lengths over the same backing array hold no new row. A completion replaces
// the slice with a fresh ordered allocation, whose first element differs.
func sameScanResults(a, b []scan.Result) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	return &a[0] == &b[0]
}

// projectScanSignals copies the canonical scanner state into the window signals.
func (a *app) projectScanSignals(w *windowSignals) {
	sc := &w.scan
	snap := a.snapshotScanState()
	sc.mode.Set(a.scanMode)
	sc.total.Set(snap.total)
	sc.completed.Set(snap.completed)
	sc.found.Set(snap.found)
	sc.template.Set(a.scanTemplate)
	sc.customUA.Set(a.scanCustomUA)
	sc.err.Set(snap.err)
	sc.advancedOpen.Set(a.scanAdvancedOpen)
	sc.running.Set(snap.running)
	sc.cancelling.Set(snap.cancelling)
	sc.saving.Set(snap.saving)
	sc.exporting.Set(snap.exporting)
	sc.phase.Set(snap.phase)
	sc.results.Set(snap.results)
}

// mountScanModal mounts the fallback scanner modal inside the main window when no
// independent scan window is wired (or while one is being opened).
func (a *app) mountScanModal(w *windowSignals) {
	sc := a.mountScanSignals(w)
	tr := trFunc(w)
	open := ui.NewSignal(a.scanModalOpen)
	a.watchWindowUI(w, changeScan|changeModal, func() {
		open.Set(a.scanModalOpen)
	})
	ui.Show(func() bool {
		// Follow the open flag so opening the tool re-checks the window gate: the
		// standalone scan window (when wired) sets the same flag, and must not also
		// paint the main-window modal.
		open.Get()
		return !a.hasScanWindow()
	}, func() {
		lobeModalKeyed("modal-scan-tool", open, func() {
			if a.isScanSaving() {
				// A save owns the results this modal is showing: re-open rather
				// than let Escape or a backdrop press dismiss it mid-write. The
				// completion closes the window when that save succeeds.
				open.Set(true)
				return
			}
			a.stopScanTool()
			a.scanModalOpen = false
			a.publishUI(changeScan)
		}, func() {
			col := ui.Column().Style(
				s.Width(func() s.Length { return s.Length(scanModalWidth(w)) }),
				s.Height(func() s.Length { return s.Length(scanModalHeight(w)) }),
				s.Gap(8),
			)
			col.Children(func() {
				// Match scanWindowView: Escape stops a running scan (and stays a no-op
				// while cancellation is winding down or a save is writing) instead of
				// letting the modal backdrop's generic Escape handler close the
				// scanner. Backdrop clicks and the header close button still close the
				// modal.
				ui.Show(func() bool { return sc.running.Get() || sc.saving.Get() }, func() {
					ui.Box().OverlayShortcut(0, ui.KeyEscape, func() {
						if ui.Current().ShortcutRepeated() {
							return
						}
						if a.isScanSaving() {
							return
						}
						a.cancelScanRun(false)
					})
				})
				saving := func() bool { return sc.saving.Get() }
				ui.Column().Style(s.Width(s.Fill), s.Gap(8), s.NoShrink(true)).Disabled(saving).Children(func() {
					lobeModalHeader(tr("扫源工具"), saving, "scan-close", tr("关闭"), func() {
						if a.isScanSaving() {
							return
						}
						a.stopScanTool()
						a.scanModalOpen = false
						a.publishUI(changeScan)
					})
				})
				// The body is the flex remainder of the fixed-height panel: the results area
				// shrinks before the footer, so the action bar keeps its space at 720x480 even
				// with Advanced Options expanded.
				ui.Column().Style(
					s.Width(s.Fill),
					s.Grow(1),
					s.Shrink(1),
					s.MinHeight(0),
					s.Gap(8),
				).Children(func() {
					a.renderScanToolBody(w, false)
				})
			})
		})
	})
}

// scanModalWidth and scanModalHeight size the fallback panel to the main window.
func scanModalWidth(w *windowSignals) float32 {
	winW := w.size.Get().Width
	modalW := float32(740)
	if winW > 0 {
		modalW = min(modalW, max(float32(360), winW-48))
	}
	return modalW
}

func scanModalHeight(w *windowSignals) float32 {
	winH := w.size.Get().Height
	modalH := float32(520)
	if winH > 0 {
		modalH = min(modalH, max(float32(280), winH-48))
	}
	return modalH
}

// scanSignalCounters derives the found / failed / total triad from the window
// signals, matching scanSnapshotCounters for the render path.
func scanSignalCounters(sc *scanSignals) (found, failed, total int) {
	found = max(sc.found.Get(), len(sc.results.Get()))
	failed = max(0, sc.completed.Get()-found)
	total = sc.total.Get()
	return found, failed, total
}

func (a *app) renderScanToolBody(w *windowSignals, standalone bool) {
	tr := trFunc(w)
	trText := func(key string) string { return i18n.T(a.settings.language, key) }
	sc := &w.scan
	formDisabled := func() bool { return sc.running.Get() || sc.saving.Get() }
	winW := func() float32 {
		width := w.size.Get().Width
		if !standalone && width > 0 {
			width = min(width-48, 740)
		} else if width > 0 {
			width -= 44
		}
		return width
	}
	compact := func() bool {
		ww := winW()
		return ww > 0 && ww < 620
	}
	playWidth := func() float32 {
		shaped := ui.ShapeText(tr("试播")(), s.FontSize(12), 0)
		return max(float32(72), shaped.Width+24)
	}
	showName := func() bool { return winW() <= 0 || winW() >= playWidth()+360 }

	// One snapshot of the result slice drives the header's audio column and the
	// 1080P/4K actions; scanResultPresentation only walks the newly appended
	// rows, so a scanning burst never re-scans the whole slice.
	var presentation scanResultPresentation
	hasAudio := ui.NewSignal(false)
	maxHeight := ui.NewSignal(0)
	ui.WatchFunc(sc.results.Get, func(results, _ []scan.Result) {
		presentation.update(results)
		hasAudio.Set(presentation.hasAudio)
		maxHeight.Set(presentation.maxHeight)
	}, nil)
	showAudio := func() bool { return !compact() && (winW() <= 0 || winW() >= 720) && hasAudio.Get() }

	// The enhanced-mode box follows the canonical mode through its projection:
	// a detached signal would keep showing the value it was built with.
	enhanced := ui.NewSignal(a.scanMode == 1)
	ui.Watch(sc.mode.Get, func(mode, _ int) { enhanced.Set(mode == 1) })

	// Proxy selector defaults to direct for rtp:// and udp:// templates unless
	// the user explicitly selects a proxy in the scan modal.
	scanProxySig := ui.NewSignal(a.scanEffectiveProxyChoice(sc.template.Peek()))
	ui.Watch(sc.template.Get, func(tpl, _ string) {
		scanProxySig.Set(a.scanEffectiveProxyChoice(tpl))
	})

	ui.Shortcut(ui.Cmd, ui.KeyEnter, func() {
		if formDisabled() {
			return
		}
		a.scanTemplate = sc.template.Peek()
		a.startScanTool()
	})

	// Top URL template bar + Start/Stop button on one clean row (matches APTV Scanner).
	ui.Column().Style(s.Width(s.Fill), s.Gap(6), s.NoShrink(true)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Column().Style(s.Grow(1), s.MinWidth(0)).Children(func() {
				in := lobeInput(sc.template, staticStr("http://ip:port/000000001000(0-9)/index.m3u8"), formDisabled, func() bool {
					return sc.err.Get() != ""
				})
				in.OnChange(func() {
					a.scanTemplate = sc.template.Peek()
					if sc.err.Peek() != "" {
						a.setScanErr("")
					}
				})
				in.OnSubmit(func() {
					a.scanTemplate = sc.template.Peek()
					if !formDisabled() {
						a.startScanTool()
					}
				})
			})
			ui.Show(sc.running, func() {
				action.Button(tr("停止扫描"), action.ButtonProps{
					Variant: action.Default,
				}).Key("scan-cancel").Disabled(sc.cancelling).OnClick(func() {
					a.cancelScanRun(false)
				})
			}, func() {
				action.Button(tr("开始扫描"), action.ButtonProps{
					Variant: action.Primary,
				}).Key("scan-start").Disabled(sc.saving).OnClick(func() {
					a.scanTemplate = sc.template.Peek()
					a.startScanTool()
				})
			})
		})

		ui.Show(func() bool { return sc.err.Get() != "" }, func() {
			ui.Text(sc.err).Style(s.FontSize(11.5), theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.TextColor(tk.Error)
			}))
		}, func() {
			ui.Text(func() string {
				tpl := sc.template.Get()
				if cnt, err := scan.CountCandidates(tpl, defaultScanMaxCandidates); err == nil {
					return fmt.Sprintf(tr("将展开 %d 个候选地址（上限 %d）")(), cnt, defaultScanMaxCandidates)
				}
				return tr("示例：http://192.168.1.1:8080/rtp/239.0.0.(1-254):5140 · 支持 (0-9)/(00-99)/(0-f)")()
			}).Style(
				s.FontSize(11.5),
				s.SingleLine(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
			).TooltipTruncated()
		})
	})

	// Collapsible Advanced Options disclosure (APTV 09-scan-advanced.png).
	ui.Column().Style(s.Width(s.Fill), s.Gap(4), s.NoShrink(true)).Children(func() {
		advBtn := ui.ButtonBase().Key("scan-adv-toggle").Style(
			s.Direction(s.Horizontal),
			s.AlignSelf(s.Start),
			s.Justify(s.Start),
			s.Align(s.Center),
			s.Gap(5),
			s.Padding(2, 4),
			s.Cursor(s.CursorPointer),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(
					s.Radius(tk.BorderRadiusXS),
					s.Hover(s.Background(tk.FillQuaternary)),
				)
			}),
		).Label(tr("高级选项"))
		advBtn.Children(func() {
			ui.Icon(func() *ui.SVG {
				if sc.advancedOpen.Get() {
					return lucide.ChevronDown()
				}
				return lobeDisclosureChevron()()
			}).Style(s.FontSize(13), theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.TextColor(tk.TextSecondary)
			}))
			ui.Text(tr("高级选项")).Style(
				s.FontSize(12.5),
				s.FontWeight(s.Medium),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }),
			)
		})
		advBtn.OnClick(func() {
			a.scanAdvancedOpen = !a.scanAdvancedOpen
			sc.advancedOpen.Set(a.scanAdvancedOpen)
		})

		ui.Show(sc.advancedOpen, func() {
			layout.Block(layout.BlockProps{
				Variant: layout.BlockOutlined,
			}).Style(
				s.Width(s.Fill),
				s.Padding(func() s.Edges {
					pad := float32(12)
					if compact() {
						pad = 8
					}
					return s.Edges{Top: pad, Right: 14, Bottom: pad, Left: 14}
				}),
				s.Gap(func() float32 {
					if compact() {
						return 6
					}
					return 10
				}),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadius) }),
			).Children(func() {
				fields := ui.Row().Style(
					s.Width(s.Fill),
					s.Align(s.Start),
					s.Gap(func() float32 {
						if compact() {
							return 6
						}
						return 12
					}),
					s.Direction(func() s.Axis {
						if compact() {
							return s.Vertical
						}
						return s.Horizontal
					}),
				)
				fields.Children(func() {
					ua := ui.Field("User-Agent", func() {
						in := lobeInput(sc.customUA, tr("留空使用全局默认 User-Agent"), formDisabled, staticBool(false))
						in.OnChange(func() { a.scanCustomUA = sc.customUA.Peek() })
					}).Style(s.MinWidth(0))
					ua.Style(s.Dynamic(func() s.Attr {
						if compact() {
							return s.Width(s.Fill)
						}
						return s.Grow(1)
					}))
					ui.Row().Style(s.Gap(12), s.Wrap(true)).Children(func() {
						// ui.Field takes its label as a plain string, and rebuilding
						// the field on a live locale change would destroy the
						// field.Number control inside it, which owns an
						// uncommitted typed draft and the keyboard focus. Keep each
						// control mounted and translate only its label text, in
						// ui.Field's visual style.
						scanNumberField := func(labelKey string, input func() ui.Element) {
							ui.Column().Style(s.Gap(6), s.MinWidth(0)).Children(func() {
								label := ui.Text(func() string {
									return i18n.TForLang(w.appearance.resolvedLang.Get(), labelKey)
								}).Style(s.FontWeight(s.Medium))
								ui.Column().Style(s.Gap(6)).Children(func() {
									input().LabelledBy(label)
								})
							})
						}
						scanNumberField("并发数", func() ui.Element {
							return lobeNumberInput(sc.concurrency, 1, 99, 1, formDisabled, func(v float64) {
								a.scanConcurrency = v
							})
						})
						scanNumberField("超时（秒）", func() ui.Element {
							return lobeNumberInput(sc.timeout, 1, 99, 1, formDisabled, func(v float64) {
								a.scanTimeout = v
							})
						})
					})
				})
				ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
					label := ui.Text(tr("代理")).Style(s.FontWeight(s.Medium), s.NoShrink(true))
					ui.Column().Style(s.Grow(1), s.MinWidth(0)).Children(func() {
						sel := lobeSelectOptions(scanProxySig,
							func() []field.SelectOption {
								return buildProxySelectOptions(w.settings.userProxies.Get(), w.appearance.resolvedLang.Get())
							},
							0, formDisabled,
							func(v string) {
								a.setScanProxyChoice(v)
								scanProxySig.Set(v)
							})
						sel.LabelledBy(label)
					})
				})
				ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
					label := tr("增强模式（支持组播/RTSP 探测与分辨率/编码识别）")
					cb := choice.Checkbox(enhanced, staticStr(""), choice.CheckboxProps{}).
						Label(label).Disabled(formDisabled).Style(s.NoShrink(true))
					text := ui.Text(label).Style(s.MinWidth(0), s.Grow(1))
					cb.LabelledBy(text)
					cb.OnChange(func() {
						a.scanMode = 0
						if enhanced.Peek() {
							a.scanMode = 1
						}
						sc.mode.Set(a.scanMode)
					})
				})
			})
		})
	})

	// Multi-column results table (primary visible region). In the fallback modal it must give
	// height back to the footer when Advanced Options expands, so its minimum is lower there
	// and it also shrinks; the standalone window keeps the roomier floor.
	resultsMinHeight := float32(140)
	if !standalone {
		resultsMinHeight = 72
	}
	header := func(key string, width float32) {
		ui.Text(tr(key)).Style(
			s.FontSize(11.5),
			s.FontWeight(s.Semibold),
			s.Width(width),
			s.SingleLine(true),
			s.NoShrink(true),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }),
		)
	}
	layout.Block(layout.BlockProps{
		Variant: layout.BlockOutlined,
	}).Style(
		s.Width(s.Fill),
		s.Grow(1),
		s.Shrink(1),
		s.MinHeight(resultsMinHeight),
		s.Overflow(s.Clip),
		theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadiusLG) }),
	).Children(func() {
		// Table header row.
		ui.Row().Style(
			s.Width(s.Fill),
			s.Padding(8, 12),
			s.Gap(8),
			s.Align(s.Center),
			s.NoShrink(true),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.FillQuaternary) }),
		).Children(func() {
			header("序号", 32)
			ui.Show(showName, func() { header("名称", 96) })
			// 编码 and 帧率 are the first columns to go when the window is narrow: the
			// address keeps its room instead of being squeezed out of the row.
			ui.Show(func() bool { return !compact() }, func() { header("编码", 56) })
			ui.Show(showAudio, func() { header("音频", 56) })
			header("分辨率", 76)
			ui.Show(func() bool { return !compact() }, func() { header("帧率", 46) })
			header("延迟", 56)
			ui.Text(tr("地址")).Style(
				s.Font("monospace"),
				s.FontSize(11.5),
				s.FontWeight(s.Semibold),
				s.Grow(1),
				s.MinWidth(0),
				s.SingleLine(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }),
			)
			ui.Box().Style(s.Width(playWidth), s.NoShrink(true))
		})
		layout.Divider(layout.DividerProps{})

		ui.Show(func() bool { return len(sc.results.Get()) == 0 }, func() {
			ui.Column().Style(
				s.Width(s.Fill),
				s.Grow(1),
				s.Align(s.Center),
				s.Justify(s.Center),
				s.Padding(24),
			).Children(func() {
				ui.Text(func() string {
					switch {
					case sc.running.Get():
						return tr("正在探测候选地址...")()
					case sc.total.Get() > 0:
						return tr("未发现可用频道")()
					}
					return tr("输入包含区间表达式的地址并点击「开始扫描」")()
				}).Style(s.FontSize(13), theme.Style(func(tk *theme.Tokens) s.Attr {
					return s.TextColor(tk.TextDescription)
				}))
			})
		}, func() {
			// Virtual list: only the rows in view are built, so thousands of scan hits
			// stay cheap, and each row keeps its identity by candidate index.
			ui.List(sc.results, func(r scan.Result) int { return r.Candidate.Index }, func(r scan.Result, row ui.ListRow) {
				a.renderScanResultRow(w, r, row, compact, showName, showAudio, playWidth)
			}).Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0))
		})
	})

	// Footer: progress + counters + Export + Add as Config (All / 1080P+ / 4K+).
	ui.Column().Style(s.Width(s.Fill), s.Gap(8), s.NoShrink(true)).Children(func() {
		ui.Show(func() bool { return sc.running.Get() || sc.total.Get() > 0 }, func() {
			feedback.Progress(func() float64 {
				total := sc.total.Get()
				if total <= 0 {
					return 0
				}
				return float64(sc.completed.Get()) * 100 / float64(total)
			}, feedback.ProgressProps{
				StatusSource: func() feedback.ProgressStatus {
					switch sc.phase.Get() {
					case scan.PhaseCompleted:
						return feedback.ProgressSuccess
					case scan.PhaseCancelled:
						return feedback.ProgressNormal
					}
					return feedback.ProgressActive
				},
				Size:     theme.Small,
				ShowInfo: true,
				DescriptionText: func() string {
					found, failed, total := scanSignalCounters(sc)
					status := fmt.Sprintf(tr("进度 %d / %d · 发现可用 %d 条 · 失败 %d")(), sc.completed.Get(), total, found, failed)
					switch sc.phase.Get() {
					case scan.PhaseCompleted:
						status += tr("（已完成）")()
					case scan.PhaseCancelled:
						status += tr("（已取消）")()
					}
					return status
				},
			}).Key("scan-progress")
		})

		ui.Row().Style(
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Justify(s.End),
			s.Gap(8),
			s.Wrap(true),
		).Children(func() {
			// The idle all-zero strip (成功: 0 失败: 0 共: 0) said nothing and is gone; it
			// stays once a scan has produced results. Its three counters come from the same
			// signals as the progress line above, so the two can never disagree.
			ui.Show(func() bool {
				return standalone && (sc.running.Get() || sc.total.Get() > 0 || len(sc.results.Get()) > 0)
			}, func() {
				ui.Text(func() string {
					found, failed, total := scanSignalCounters(sc)
					return scanSummaryText(string(w.appearance.resolvedLang.Get()), found, failed, total)
				}).Style(
					s.FontSize(12),
					s.Grow(1),
					s.MinWidth(0),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
				)
			})
			ui.Show(func() bool { return len(sc.results.Get()) > 0 && !sc.running.Get() }, func() {
				action.Button(tr("导出 M3U"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Key("scan-export").Disabled(sc.exporting).OnClick(a.exportScanResultsM3UAsync)
				ui.Show(func() bool { return maxHeight.Get() >= 1080 }, func() {
					action.Button(tr("仅 1080P+"), action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Key("scan-add-1080").Disabled(sc.saving).OnClick(func() {
						a.saveScanResultsAsConfig(1080, "1080P+")
					})
				})
				ui.Show(func() bool { return maxHeight.Get() >= 2160 }, func() {
					action.Button(tr("仅 4K+"), action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Key("scan-add-4k").Disabled(sc.saving).OnClick(func() {
						a.saveScanResultsAsConfig(2160, "4K+")
					})
				})
				action.Button(tr("全部添加"), action.ButtonProps{
					Variant: action.Primary,
					Size:    theme.Small,
				}).Key("scan-add-all").Disabled(sc.saving).OnClick(func() {
					a.saveScanResultsAsConfig(0, trText("全部"))
				})
			})
		})
	})
}

// scanRowTextEls, when a test sets it, receives each result row's name and
// address text elements, so the test can read their Truncated state;
// production leaves it nil.
var scanRowTextEls func(index int, nameEl, urlEl ui.Element)

// renderScanResultRow renders one virtualized scan hit.
func (a *app) renderScanResultRow(w *windowSignals, r scan.Result, row ui.ListRow, compact, showName, showAudio func() bool, playWidth func() float32) {
	tr := trFunc(w)
	codec, res, fps, lat, audio := scanResultLabels(r)
	indexKey := strconv.Itoa(r.Candidate.Index)
	var nameEl, urlEl ui.Element
	ui.Column().Style(s.Width(s.Fill)).Children(func() {
		ui.Show(func() bool { return row.Index() > 0 }, func() {
			layout.Divider(layout.DividerProps{})
		})
		ui.Row().Key("scan-hit-"+indexKey).Style(
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Gap(8),
			s.Padding(7, 12),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Hover(s.Background(tk.FillQuaternary))
			}),
		).Children(func() {
			ui.Text(func() string { return fmt.Sprintf("%02d", row.Index()+1) }).Style(
				s.FontSize(12),
				s.Font("monospace"),
				s.Width(32),
				s.SingleLine(true),
				s.NoShrink(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
			)
			ui.Show(showName, func() {
				nameEl = ui.Text(r.Candidate.Name).Style(
					s.FontSize(12.5),
					s.FontWeight(s.Medium),
					s.Width(96),
					s.SingleLine(true),
					s.NoShrink(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }),
				)
			})
			ui.Show(func() bool { return !compact() }, func() {
				ui.Text(codec).Style(
					s.FontSize(11.5),
					s.Width(56),
					s.SingleLine(true),
					s.NoShrink(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }),
				)
			})
			ui.Show(showAudio, func() {
				ui.Text(audio).Style(
					s.FontSize(11.5),
					s.Width(56),
					s.SingleLine(true),
					s.NoShrink(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }),
				)
			})
			ui.Box().Style(s.Width(76), s.NoShrink(true)).Children(func() {
				if r.Meta.DPI != "" {
					lobeTag(r.Meta.DPI, display.TagInfo, display.TagFilled)
				} else {
					ui.Text(res).Style(
						s.FontSize(11.5),
						s.SingleLine(true),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }),
					)
				}
			})
			ui.Show(func() bool { return !compact() }, func() {
				ui.Text(fps).Style(
					s.FontSize(11.5),
					s.Width(46),
					s.SingleLine(true),
					s.NoShrink(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }),
				)
			})
			ui.Text(lat).Style(
				s.FontSize(11.5),
				s.Width(56),
				s.SingleLine(true),
				s.NoShrink(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }),
			)
			urlEl = ui.Text(redactDisplayURL(r.Candidate.URL)).Style(
				s.Font("monospace"),
				s.FontSize(11.5),
				s.Grow(1),
				s.MinWidth(0),
				s.SingleLine(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
			)
			if scanRowTextEls != nil {
				scanRowTextEls(r.Candidate.Index, nameEl, urlEl)
			}
			action.Button(tr("试播"), action.ButtonProps{
				Variant: action.Filled,
				Size:    theme.Small,
			}).Key("scan-play-"+indexKey).Style(s.Width(playWidth), s.NoShrink(true)).OnClick(func() {
				ch := a.scanResultChannel(r)
				a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
			})
		})
	})
}

// scanResultLabels formats one scan hit's table cells.
func scanResultLabels(r scan.Result) (codec, res, fps, lat, audio string) {
	codec, res, fps, lat, audio = "--", "--", "--", "--", "--"
	if r.Meta.Codec != "" {
		codec = strings.ToUpper(r.Meta.Codec)
	}
	if r.Meta.DPI != "" {
		res = r.Meta.DPI
	} else if r.Meta.Width > 0 && r.Meta.Height > 0 {
		res = fmt.Sprintf("%dx%d", r.Meta.Width, r.Meta.Height)
	}
	if r.Meta.FPS > 0 {
		fps = fmt.Sprintf("%.0f", r.Meta.FPS)
	}
	if r.Meta.Latency > 0 {
		lat = strconv.FormatInt(r.Meta.Latency.Milliseconds(), 10) + "ms"
	}
	if audioLayout := strings.TrimSpace(r.Meta.AudioLayout); audioLayout != "" {
		audio = audioLayout
	}
	return codec, res, fps, lat, audio
}
