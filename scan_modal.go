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
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/choice"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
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
// immutable prefix until the next run or the final ordered result replaces it.
type scanResultPresentation struct {
	first     *scan.Result
	count     int
	hasAudio  bool
	maxHeight int
	rows      map[int]scanResultRow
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

type scanResultRow struct {
	rowKey, playKey              string
	number, codec, res, fps, lat string
	audio                        string
}

func (p *scanResultPresentation) row(i int, r scan.Result) scanResultRow {
	if cached, ok := p.rows[i]; ok {
		return cached
	}
	index := strconv.Itoa(r.Candidate.Index)
	row := scanResultRow{
		rowKey: "scan-hit-" + index, playKey: "scan-play-" + index,
		number: fmt.Sprintf("%02d", i+1), codec: "--", res: "--", fps: "--", lat: "--", audio: "--",
	}
	if r.Meta.Codec != "" {
		row.codec = strings.ToUpper(r.Meta.Codec)
	}
	if r.Meta.DPI != "" {
		row.res = r.Meta.DPI
	} else if r.Meta.Width > 0 && r.Meta.Height > 0 {
		row.res = fmt.Sprintf("%dx%d", r.Meta.Width, r.Meta.Height)
	}
	if r.Meta.FPS > 0 {
		row.fps = fmt.Sprintf("%.0f", r.Meta.FPS)
	}
	if r.Meta.Latency > 0 {
		row.lat = strconv.FormatInt(r.Meta.Latency.Milliseconds(), 10) + "ms"
	}
	if audio := strings.TrimSpace(r.Meta.AudioLayout); audio != "" {
		row.audio = audio
	}
	if p.rows == nil {
		p.rows = make(map[int]scanResultRow)
	}
	// Keep text for recently built rows bounded when scrolling a long scan.
	if len(p.rows) >= 512 {
		clear(p.rows)
	}
	p.rows[i] = row
	return row
}

func (a *app) setScanErr(msg string) {
	scanStateMu.Lock()
	a.scanErr = msg
	scanStateMu.Unlock()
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
		a.invalidateWindowScope(winScopeScan | winScopeMain)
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

	scanProxyURL, proxyErr := a.resolveProxyURLForChannel(nil, nil)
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
		DisableSystemProxy: !a.settings.useSystemHTTPProxy,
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
	// Player / Settings / Browser / Quick Play no longer repaint on every scan tick.
	progressScope := winScopeScan | winScopeMain
	if a.hasScanWindow() {
		progressScope = winScopeScan
	}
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
			a.dispatchTo(progressScope, func() {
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
		a.dispatchTo(progressScope, func() {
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
				var exp *scan.ExpansionError
				if errors.As(runErr, &exp) {
					a.scanErr = scanTemplateErrorText(lang, runErr)
				} else {
					a.scanErr = runErr.Error()
				}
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
	const scope = winScopeScan | winScopeMain
	a.invalidateWindowScope(scope)
	go func() {
		var complete func()
		defer func() {
			// Release before repainting so cancellation also re-enables the button.
			a.endScanExport()
			if a.isShuttingDown() {
				return
			}
			a.dispatchTo(scope, func() {
				if complete != nil {
					complete()
				}
			})
		}()
		outPath, err := save(mygo.SaveDialogOptions{
			Parent:      win,
			Title:       title,
			DefaultPath: defaultPath,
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
func (a *app) scanWindowView(c *ui.Context) {
	_ = applyAPTVTheme(c, false, a.settings.appearance, a.settings.language)
	lobeApplyLangDirection(c, a.settings.language)
	tk := lobeTokens(c)
	c.Root().Background(tk.BgLayout)
	// A fresh Escape stops a running scan or closes the idle window.
	c.OnWindowShortcut(0, ui.KeyEscape, func() {
		if c.ShortcutRepeated() {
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

	ui.Column(c.Key("scan-win-root")).Fill().Padding(18, 22, 18, 22).Gap(12).Children(func() {
		a.renderScanToolBody(c, true)
	})
	a.flushToasts(c)
}

// renderScanModal renders a fallback modal only when no independent scan window hook is wired (e.g. headless tests).
func (a *app) renderScanModal(c *ui.Context) {
	if a.hasScanWindow() {
		return
	}
	winW, winH := c.Size()
	modalW := float32(740)
	if winW > 0 {
		modalW = min(modalW, max(float32(360), winW-48))
	}
	modalH := float32(520)
	if winH > 0 {
		modalH = min(modalH, max(float32(280), winH-48))
	}
	open := a.scanModalOpen
	m := lobeModalKeyed(c, "modal-scan-tool", &open, func() {
		col := ui.Column(c).Width(modalW).Height(modalH).Gap(8)
		if a.snapshotScanState().running {
			// Match scanWindowView: Escape stops a running scan (and stays a no-op
			// while cancellation is winding down) instead of letting the modal
			// backdrop's generic Escape handler close the scanner. Backdrop clicks
			// and the header close button still close the modal.
			if col.OverlayShortcut(0, ui.KeyEscape) && !c.ShortcutRepeated() && !a.isScanSaving() {
				a.cancelScanRun(false)
			}
		}
		col.Children(func() {
			saving := a.isScanSaving()
			ui.Column(c).FillWidth().Gap(8).Shrink(0).Disabled(saving).Children(func() {
				lobeModalHeader(c, i18n.T(a.settings.language, "扫源工具"), saving, "scan-close", i18n.T(a.settings.language, "关闭"), func() {
					if a.isScanSaving() {
						return
					}
					a.stopScanTool()
					a.scanModalOpen = false
				})
			})
			// The body is the flex remainder of the fixed-height panel: the results area
			// shrinks before the footer, so the action bar keeps its space at 720x480 even
			// with Advanced Options expanded.
			ui.Column(c).FillWidth().Grow(1).Shrink(1).MinHeight(0).Gap(8).Children(func() {
				a.renderScanToolBody(c, false)
			})
		})
	})
	if m.Dismissed() && !a.isScanSaving() {
		a.stopScanTool()
		a.scanModalOpen = false
	}
}

func (a *app) renderScanToolBody(c *ui.Context, standalone bool) {
	tk := lobeTokens(c)
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	// One snapshot for the whole pass: the scan goroutine may publish results between
	// frames, but a single render must see a consistent state and must never touch the
	// shared fields directly.
	snap := a.snapshotScanState()
	presentation := ui.Local(c.Root(), "scan-result-presentation", func() scanResultPresentation { return scanResultPresentation{} })
	presentation.update(snap.results)
	winW, _ := c.Size()
	if !standalone && winW > 0 {
		winW = min(winW-48, 740)
	} else if winW > 0 {
		winW -= 44
	}
	compact := winW > 0 && winW < 620
	advancedPadding, advancedGap, fieldGap := float32(12), float32(10), float32(12)
	if compact {
		advancedPadding, advancedGap, fieldGap = 8, 6, 6
	}
	playLabel := tr("试播")
	playTextWidth, _ := c.MeasureText(0, ui.Span{Text: playLabel, Size: 12})
	playWidth := max(float32(72), playTextWidth+24)
	showName := winW <= 0 || winW >= playWidth+360
	formDisabled := snap.running || snap.saving
	canStart := !formDisabled
	if canStart {
		c.OnWindowShortcut(ui.Cmd, ui.KeyEnter, a.startScanTool)
	}
	// APTV Ch. 5.9.2: the media probe also reports the audio layout. Show it beside
	// 编码/帧率 only when a result actually carries one and the row has the width for it.
	showAudio := !compact && (winW <= 0 || winW >= 720) && presentation.hasAudio

	// Top URL template bar + Start/Stop button on one clean row (matches APTV Scanner).
	ui.Column(c).FillWidth().Gap(6).Shrink(0).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Column(c).Grow(1).MinWidth(0).Children(func() {
				in := lobeInput(c.Key("scan-tpl"), &a.scanTemplate, "http://ip:port/000000001000(0-9)/index.m3u8", formDisabled, snap.err != "")
				if in.Changed() && snap.err != "" {
					a.setScanErr("")
				}
				if in.Submitted() && canStart {
					a.startScanTool()
				}
			})
			if snap.running {
				if action.Button(c.Key("scan-cancel"), tr("停止扫描"), action.ButtonProps{
					Variant: action.Default,
				}).Disabled(snap.cancelling).Clicked() {
					a.cancelScanRun(false)
				}
			} else {
				if action.Button(c.Key("scan-start"), tr("开始扫描"), action.ButtonProps{
					Variant: action.Primary,
				}).Disabled(snap.saving).Clicked() {
					a.startScanTool()
				}
			}
		})

		previewHint := tr("示例：http://192.168.1.1:8080/rtp/239.0.0.(1-254):5140 · 支持 (0-9)/(00-99)/(0-f)")
		if cnt, err := scan.CountCandidates(a.scanTemplate, defaultScanMaxCandidates); err == nil {
			previewHint = fmt.Sprintf(tr("将展开 %d 个候选地址（上限 %d）"), cnt, defaultScanMaxCandidates)
		}
		if snap.err != "" {
			ui.Text(c, snap.err).FontSize(11.5).TextColor(tk.Error)
		} else {
			ui.Text(c, previewHint).FontSize(11.5).TextColor(tk.TextDescription).SingleLine()
		}
	})

	// Collapsible Advanced Options disclosure (APTV 09-scan-advanced.png).
	ui.Column(c).FillWidth().Gap(4).Shrink(0).Children(func() {
		advBtn := ui.ButtonBase(c.Key("scan-adv-toggle")).Row().AlignSelf(ui.Start).Justify(ui.Start).AlignItems(ui.Center).Gap(5).
			Padding(2, 4).Radius(tk.BorderRadiusXS).Cursor(ui.CursorPointer).Label(tr("高级选项"))
		if advBtn.Hovered() {
			advBtn.Background(tk.FillQuaternary)
		}
		advBtn.Children(func() {
			chev := lobeDisclosureChevron(c)
			if a.scanAdvancedOpen {
				chev = lucide.ChevronDown()
			}
			ui.Icon(c, chev).FontSize(13).TextColor(tk.TextSecondary)
			ui.Text(c, tr("高级选项")).FontSize(12.5).FontWeight(500).TextColor(tk.TextSecondary)
		})
		if advBtn.Clicked() {
			a.scanAdvancedOpen = !a.scanAdvancedOpen
		}

		if a.scanAdvancedOpen {
			layout.Block(c, layout.BlockProps{
				Variant: layout.BlockOutlined,
			}).FillWidth().Radius(tk.BorderRadius).Padding(advancedPadding, 14).Gap(advancedGap).Children(func() {
				fields := ui.Row(c).FillWidth().Gap(fieldGap).AlignItems(ui.Start)
				if compact {
					fields.Column()
				}
				fields.Children(func() {
					ua := ui.Field(c.Key("f-scan-ua"), "User-Agent", func() {
						lobeInput(c.Key("scan-ua"), &a.scanCustomUA, tr("留空使用全局默认 User-Agent"), formDisabled, false).MinWidth(0)
					}).MinWidth(0)
					if compact {
						ua.FillWidth()
					} else {
						ua.Grow(1)
					}
					ui.Row(c).Gap(12).Wrap().Children(func() {
						ui.Field(c.Key("f-scan-conc"), tr("并发数"), func() {
							lobeNumberInput(c.Key("scan-conc"), &a.scanConcurrency, 1, 99, 1, formDisabled)
						}).MinWidth(0)
						ui.Field(c.Key("f-scan-to"), tr("超时（秒）"), func() {
							lobeNumberInput(c.Key("scan-to"), &a.scanTimeout, 1, 99, 1, formDisabled)
						}).MinWidth(0)
					})
				})
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
					enh := a.scanMode == 1
					label := tr("增强模式（支持组播/RTSP 探测与分辨率/编码识别）")
					cb := choice.Checkbox(c.Key("scan-enhanced-cb"), &enh, "", choice.CheckboxProps{}).
						Label(label).Disabled(formDisabled).Shrink(0)
					text := ui.Text(c, label).MinWidth(0).Grow(1)
					cb.LabelledBy(text).OnChange(func() {
						a.scanMode = 0
						if enh {
							a.scanMode = 1
						}
					})
				})
			})
		}
	})

	// Multi-column results table (primary visible region). In the fallback modal it must give
	// height back to the footer when Advanced Options expands, so its minimum is lower there
	// and it also shrinks; the standalone window keeps the roomier floor.
	resultsMinHeight := float32(140)
	if !standalone {
		resultsMinHeight = 72
	}
	layout.Block(c, layout.BlockProps{
		Variant: layout.BlockOutlined,
	}).FillWidth().Grow(1).Shrink(1).MinHeight(resultsMinHeight).Radius(tk.BorderRadiusLG).Clip().Children(func() {
		// Table header row.
		ui.Row(c).FillWidth().Padding(8, 12).Gap(8).AlignItems(ui.Center).Background(tk.FillQuaternary).Shrink(0).Children(func() {
			ui.Text(c, tr("序号")).FontSize(11.5).FontWeight(600).TextColor(tk.TextSecondary).Width(32).SingleLine().Shrink(0)
			if showName {
				ui.Text(c, tr("名称")).FontSize(11.5).FontWeight(600).TextColor(tk.TextSecondary).Width(96).SingleLine().Shrink(0)
			}
			if !compact {
				// 编码 and 帧率 are the first columns to go when the window is narrow: the
				// address keeps its room instead of being squeezed out of the row.
				ui.Text(c, tr("编码")).FontSize(11.5).FontWeight(600).TextColor(tk.TextSecondary).Width(56).SingleLine().Shrink(0)
			}
			if showAudio {
				ui.Text(c, tr("音频")).FontSize(11.5).FontWeight(600).TextColor(tk.TextSecondary).Width(56).SingleLine().Shrink(0)
			}
			ui.Text(c, tr("分辨率")).FontSize(11.5).FontWeight(600).TextColor(tk.TextSecondary).Width(76).SingleLine().Shrink(0)
			if !compact {
				ui.Text(c, tr("帧率")).FontSize(11.5).FontWeight(600).TextColor(tk.TextSecondary).Width(46).SingleLine().Shrink(0)
			}
			ui.Text(c, tr("延迟")).FontSize(11.5).FontWeight(600).TextColor(tk.TextSecondary).Width(56).SingleLine().Shrink(0)
			ui.Text(c, tr("地址")).Font("monospace").FontSize(11.5).FontWeight(600).TextColor(tk.TextSecondary).Grow(1).MinWidth(0).SingleLine()
			ui.Box(c).Width(playWidth).Shrink(0)
		})
		layout.Divider(c, layout.DividerProps{})

		if len(snap.results) == 0 {
			ui.Column(c).FillWidth().Grow(1).Center().Padding(24).Children(func() {
				msg := tr("输入包含区间表达式的地址并点击「开始扫描」")
				if snap.running {
					msg = tr("正在探测候选地址...")
				} else if snap.total > 0 {
					msg = tr("未发现可用频道")
				}
				ui.Text(c, msg).FontSize(13).TextColor(tk.TextDescription)
			})
		} else {
			// Virtual list: only the rows in view are built, so thousands of scan hits
			// stay cheap, and each row keeps its identity by candidate index.
			ls := ui.Local(c.Root(), "scan-results-list-state", func() ui.ListState { return ui.ListState{} })
			ls.Key = func(i int) any { return snap.results[i].Candidate.Index }
			lv := ui.List(c.Key("scan-results-list"), ls, len(snap.results), func(i int) {
				r := snap.results[i]
				labels := presentation.row(i, r)
				ui.Column(c).FillWidth().Children(func() {
					if i > 0 {
						layout.Divider(c, layout.DividerProps{})
					}
					row := ui.Row(c.Key(labels.rowKey)).FillWidth().
						AlignItems(ui.Center).Gap(8).Padding(7, 12)
					if row.Hovered() {
						row.Background(tk.FillQuaternary)
					}
					row.Children(func() {
						ui.Text(c, labels.number).FontSize(12).Font("monospace").TextColor(tk.TextDescription).Width(32).SingleLine().Shrink(0)
						if showName {
							ui.Text(c, r.Candidate.Name).FontSize(12.5).FontWeight(500).TextColor(tk.Text).Width(96).SingleLine().Shrink(0)
						}
						if !compact {
							ui.Text(c, labels.codec).FontSize(11.5).TextColor(tk.TextSecondary).Width(56).SingleLine().Shrink(0)
						}
						if showAudio {
							ui.Text(c, labels.audio).FontSize(11.5).TextColor(tk.TextSecondary).Width(56).SingleLine().Shrink(0)
						}
						ui.Box(c).Width(76).Shrink(0).Children(func() {
							if r.Meta.DPI != "" {
								lobeTag(c, r.Meta.DPI, display.TagInfo, display.TagFilled)
							} else {
								ui.Text(c, labels.res).FontSize(11.5).TextColor(tk.TextSecondary).SingleLine()
							}
						})
						if !compact {
							ui.Text(c, labels.fps).FontSize(11.5).TextColor(tk.TextSecondary).Width(46).SingleLine().Shrink(0)
						}
						ui.Text(c, labels.lat).FontSize(11.5).TextColor(tk.TextSecondary).Width(56).SingleLine().Shrink(0)
						ui.Text(c, redactDisplayURL(r.Candidate.URL)).Font("monospace").FontSize(11.5).TextColor(tk.TextDescription).Grow(1).MinWidth(0).SingleLine()
						if action.Button(c.Key(labels.playKey), playLabel, action.ButtonProps{
							Variant: action.Filled,
							Size:    theme.Small,
						}).Width(playWidth).Shrink(0).Clicked() {
							ch := a.scanResultChannel(r)
							a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
						}
					})
				})
			})
			lv.FillWidth().Grow(1).MinHeight(0)
		}
	})

	// Footer: progress + counters + Export + Add as Config (All / 1080P+ / 4K+).
	ui.Column(c).FillWidth().Gap(8).Shrink(0).Children(func() {
		if snap.running || snap.total > 0 {
			found, failed, total := scanSnapshotCounters(snap)
			pct := float32(0)
			if total > 0 {
				pct = float32(snap.completed) * 100 / float32(total)
			}
			status := feedback.ProgressActive
			if snap.phase == scan.PhaseCompleted {
				status = feedback.ProgressSuccess
			} else if snap.phase == scan.PhaseCancelled {
				status = feedback.ProgressNormal
			}
			statusStr := fmt.Sprintf(tr("进度 %d / %d · 发现可用 %d 条 · 失败 %d"), snap.completed, total, found, failed)
			if snap.phase == scan.PhaseCompleted {
				statusStr += tr("（已完成）")
			} else if snap.phase == scan.PhaseCancelled {
				statusStr += tr("（已取消）")
			}
			feedback.Progress(c.Key("scan-progress"), pct, feedback.ProgressProps{
				Status:   status,
				Size:     theme.Small,
				Label:    statusStr,
				ShowInfo: true,
			})
		}

		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.End).Gap(8).Wrap().Children(func() {
			// The idle all-zero strip (成功: 0 失败: 0 共: 0) said nothing and is gone; it
			// stays once a scan has produced results. Its three counters come from the same
			// snapshot as the progress line above, so the two can never disagree.
			if standalone && (snap.running || snap.total > 0 || len(snap.results) > 0) {
				found, failed, total := scanSnapshotCounters(snap)
				ui.Text(c, scanSummaryText(a.settings.language, found, failed, total)).FontSize(12).TextColor(tk.TextDescription).Grow(1).MinWidth(0)
			}
			if len(snap.results) > 0 && !snap.running {
				saving := snap.saving
				action.Button(c.Key("scan-export"), tr("导出 M3U"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Disabled(snap.exporting).OnClick(a.exportScanResultsM3UAsync)
				if presentation.maxHeight >= 1080 {
					if action.Button(c.Key("scan-add-1080"), tr("仅 1080P+"), action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Disabled(saving).Clicked() {
						a.saveScanResultsAsConfig(1080, "1080P+")
					}
				}
				if presentation.maxHeight >= 2160 {
					if action.Button(c.Key("scan-add-4k"), tr("仅 4K+"), action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Disabled(saving).Clicked() {
						a.saveScanResultsAsConfig(2160, "4K+")
					}
				}
				if action.Button(c.Key("scan-add-all"), tr("全部添加"), action.ButtonProps{
					Variant: action.Primary,
					Size:    theme.Small,
				}).Disabled(saving).Clicked() {
					a.saveScanResultsAsConfig(0, tr("全部"))
				}
			}
		})
	})
}
