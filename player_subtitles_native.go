package main

// This file bridges native embedded subtitle tracks (reported by the
// in-process player backends) and the cue index the caption overlay reads. It
// deliberately holds no UI state: player_window.go owns the render loop and
// passes the current cue slice and playback position in.

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"binggantv/internal/i18n"
	"binggantv/internal/player"
	"binggantv/internal/subtitle"
)

// subtitleTrackOffID is the backend track id that selects no embedded subtitle
// track. Both the Off choice and an external sidecar file carry it, so the
// native engine keeps its own captions hidden.
const subtitleTrackOffID = -1

// nativeSubtitleTrackLabel formats an embedded track's localized metadata.
// An empty label lets the menu supply a fallback.
func nativeSubtitleTrackLabel(trk player.BackendTrack, lang i18n.Lang) string {
	name := strings.TrimSpace(trk.Name)
	rawLanguage := strings.TrimSpace(trk.Language)
	languageLabel := audioLanguageDisplayName(rawLanguage, lang)
	if languageLabel != "" && strings.EqualFold(name, rawLanguage) {
		name = ""
	}
	if strings.EqualFold(languageLabel, name) {
		languageLabel = ""
	}
	return subtitleTrackMetadataLabel(name, languageLabel, trk.Codec)
}

func subtitleTrackMetadataLabel(name, languageLabel, codec string) string {
	parts := make([]string, 0, 3)
	if name = strings.TrimSpace(name); name != "" {
		parts = append(parts, name)
	}
	if languageLabel != "" {
		parts = append(parts, languageLabel)
	}
	if codec = strings.TrimSpace(codec); codec != "" {
		parts = append(parts, strings.ToUpper(codec))
	}
	return strings.Join(parts, " · ")
}

const (
	cueTranslationCooldown    = 30 * time.Second
	maxCueTranslationAttempts = 256
	maxCueTranslationErrors   = 256
	maxCueTranslationInFlight = 16
)

type cueAttemptQueueItem struct {
	id uint64
	at time.Time
}

// nativeSubtitleBridge caches timing information on the UI thread. Cues are
// sorted by start time. Translation updates only change their Translated field.
type nativeSubtitleBridge struct {
	sortedIdx         *subtitle.SortedCueIndex
	gen               uint64
	first             *subtitle.Cue
	length            int
	transAttempts     map[uint64]time.Time
	transAttemptQueue []cueAttemptQueueItem
	transAttemptHead  int
	transInFlight     map[uint64]struct{}
	transErrors       map[uint64]string
	transErrorQueue   []uint64
	transErrorHead    int
	lastActiveIDs     []uint64
	activeIndicesBuf  []int
	activeIDsBuf      []uint64
	lastAttemptCueID  uint64
	busyRetryPending  bool
	transAttemptLoad  uint64
	transAttemptSub   uint64
	transAttemptGen   uint64
}

// nativeSubtitleOffsetTime applies a millisecond subtitle delay to pos with
// saturating arithmetic, so a pathological delay cannot wrap around to a
// negative timeline position.
func nativeSubtitleOffsetTime(pos time.Duration, offsetMs int64) time.Duration {
	sum := pos + time.Duration(offsetMs)*time.Millisecond
	switch {
	case offsetMs > 0 && sum < pos:
		return math.MaxInt64
	case offsetMs < 0 && sum > pos:
		return math.MinInt64
	}
	return sum
}

// ActiveCues returns the indices of all cues active at pos with the user's
// subtitle delay applied, in ascending start-time (and input) order, plus the
// next playback instant at which any active cue ends or the next cue starts.
func (b *nativeSubtitleBridge) ActiveCues(cues []subtitle.Cue, gen uint64, pos time.Duration, offsetMs int64) (indices []int, nextChange time.Duration, hasNext bool) {
	b.bindCues(cues, gen)
	if len(cues) == 0 {
		return nil, 0, false
	}
	if b.sortedIdx == nil {
		b.sortedIdx = subtitle.NewSortedCueIndex(cues)
	}
	offsetMs = min(max(offsetMs, math.MinInt64/int64(time.Millisecond)), math.MaxInt64/int64(time.Millisecond))
	t := nativeSubtitleOffsetTime(pos, -offsetMs)
	b.activeIndicesBuf, nextChange, hasNext = b.sortedIdx.ActiveIndices(t, b.activeIndicesBuf[:0])
	indices = b.activeIndicesBuf
	if hasNext {
		nextChange = nativeSubtitleOffsetTime(nextChange, offsetMs)
		hasNext = nextChange > pos
	}
	return indices, nextChange, hasNext
}

func (b *nativeSubtitleBridge) clearTranslationState() {
	clear(b.transAttempts)
	b.transAttemptQueue = b.transAttemptQueue[:0]
	b.transAttemptHead = 0
	clear(b.transInFlight)
	clear(b.transErrors)
	b.transErrorQueue = b.transErrorQueue[:0]
	b.transErrorHead = 0
	b.lastActiveIDs = b.lastActiveIDs[:0]
	b.lastAttemptCueID = 0
	b.busyRetryPending = false
}

// invalidateIndices drops cached spatial lookup structures without wiping
// per-cue translation retry, in-flight, or error state (used when an embedded
// batch merges into or trims the active track while preserving surviving cues'
// stable IDs).
func (b *nativeSubtitleBridge) invalidateIndices() {
	b.sortedIdx = nil
	b.first = nil
	b.length = 0
}

// syncTranslationState clears per-cue translation retry, in-flight, and error
// state whenever the playback load, subtitle session, translation generation,
// or external retry markers reset. Call once per scheduling pass.
func (b *nativeSubtitleBridge) syncTranslationState(loadReqID, subGen, transGen uint64, lastAttempt subtitle.Cue, lastTriedAt time.Time) {
	if b.transAttemptLoad != loadReqID || b.transAttemptSub != subGen || b.transAttemptGen != transGen ||
		(lastAttempt == (subtitle.Cue{}) && lastTriedAt.IsZero()) {
		b.clearTranslationState()
		b.transAttemptLoad = loadReqID
		b.transAttemptSub = subGen
		b.transAttemptGen = transGen
	}
}

func (b *nativeSubtitleBridge) compactAttemptQueue() {
	for b.transAttemptHead < len(b.transAttemptQueue) {
		item := b.transAttemptQueue[b.transAttemptHead]
		cur, ok := b.transAttempts[item.id]
		if ok && cur.Equal(item.at) {
			break
		}
		b.transAttemptHead++
	}
	if b.transAttemptHead >= len(b.transAttemptQueue) {
		b.transAttemptQueue = b.transAttemptQueue[:0]
		b.transAttemptHead = 0
		return
	}
	if len(b.transAttemptQueue) >= 2*maxCueTranslationAttempts {
		kept := b.transAttemptQueue[:0]
		for _, item := range b.transAttemptQueue[b.transAttemptHead:] {
			if cur, ok := b.transAttempts[item.id]; ok && cur.Equal(item.at) {
				kept = append(kept, item)
			}
		}
		b.transAttemptQueue = kept
		b.transAttemptHead = 0
		return
	}
	if b.transAttemptHead >= 64 && b.transAttemptHead*2 >= len(b.transAttemptQueue) {
		n := copy(b.transAttemptQueue, b.transAttemptQueue[b.transAttemptHead:])
		b.transAttemptQueue = b.transAttemptQueue[:n]
		b.transAttemptHead = 0
	}
}

func (b *nativeSubtitleBridge) compactErrorQueue() {
	for b.transErrorHead < len(b.transErrorQueue) {
		if _, ok := b.transErrors[b.transErrorQueue[b.transErrorHead]]; ok {
			break
		}
		b.transErrorHead++
	}
	if b.transErrorHead >= len(b.transErrorQueue) {
		b.transErrorQueue = b.transErrorQueue[:0]
		b.transErrorHead = 0
		return
	}
	if len(b.transErrorQueue) >= 2*maxCueTranslationErrors {
		kept := b.transErrorQueue[:0]
		seen := make(map[uint64]struct{}, len(b.transErrors))
		for _, id := range b.transErrorQueue[b.transErrorHead:] {
			if _, ok := b.transErrors[id]; !ok {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			kept = append(kept, id)
		}
		b.transErrorQueue = kept
		b.transErrorHead = 0
		return
	}
	if b.transErrorHead >= 64 && b.transErrorHead*2 >= len(b.transErrorQueue) {
		n := copy(b.transErrorQueue, b.transErrorQueue[b.transErrorHead:])
		b.transErrorQueue = b.transErrorQueue[:n]
		b.transErrorHead = 0
	}
}

// pruneCueTranslationAttempts evicts expired cooldown entries in amortized O(1)
// time. Call once per scheduling pass instead of scanning the map on insert.
func (b *nativeSubtitleBridge) pruneCueTranslationAttempts(now time.Time) {
	for b.transAttemptHead < len(b.transAttemptQueue) {
		item := b.transAttemptQueue[b.transAttemptHead]
		cur, ok := b.transAttempts[item.id]
		if !ok || !cur.Equal(item.at) {
			b.transAttemptHead++
			continue
		}
		if now.Sub(cur) < cueTranslationCooldown {
			break
		}
		delete(b.transAttempts, item.id)
		b.transAttemptHead++
	}
	b.compactAttemptQueue()
}

func (b *nativeSubtitleBridge) canAttemptCueTranslation(cueID uint64, cue subtitle.Cue, now time.Time, lastAttempt subtitle.Cue, lastTriedAt time.Time) bool {
	if cueID == 0 {
		return false
	}
	if _, inFlight := b.transInFlight[cueID]; inFlight {
		return false
	}
	if b.lastAttemptCueID == 0 && len(b.transAttempts) == 0 && len(b.transInFlight) == 0 &&
		cue == lastAttempt && !lastTriedAt.IsZero() && now.Sub(lastTriedAt) < cueTranslationCooldown {
		return false
	}
	if triedAt, ok := b.transAttempts[cueID]; ok && now.Sub(triedAt) < cueTranslationCooldown {
		return false
	}
	return true
}

func (b *nativeSubtitleBridge) markCueTranslationInFlight(loadReqID, subGen, transGen, cueID uint64) {
	if cueID == 0 {
		return
	}
	if b.transInFlight == nil {
		b.transInFlight = make(map[uint64]struct{})
	}
	b.transAttemptLoad = loadReqID
	b.transAttemptSub = subGen
	b.transAttemptGen = transGen
	b.lastAttemptCueID = cueID
	b.transInFlight[cueID] = struct{}{}
}

func (b *nativeSubtitleBridge) clearCueTranslationInFlight(cueID uint64) {
	delete(b.transInFlight, cueID)
}

// recordCueTranslationCooldown places cueID on a 30s retry cooldown while
// strictly capping both map and FIFO slice sizes via amortized O(1) eviction.
func (b *nativeSubtitleBridge) recordCueTranslationCooldown(loadReqID, subGen, transGen, cueID uint64, now time.Time) {
	if cueID == 0 {
		return
	}
	if b.transAttempts == nil {
		b.transAttempts = make(map[uint64]time.Time)
	}
	if _, exists := b.transAttempts[cueID]; !exists {
		for len(b.transAttempts) >= maxCueTranslationAttempts && b.transAttemptHead < len(b.transAttemptQueue) {
			item := b.transAttemptQueue[b.transAttemptHead]
			b.transAttemptHead++
			if cur, ok := b.transAttempts[item.id]; ok && cur.Equal(item.at) {
				delete(b.transAttempts, item.id)
			}
		}
	}
	b.transAttemptLoad = loadReqID
	b.transAttemptSub = subGen
	b.transAttemptGen = transGen
	b.transAttempts[cueID] = now
	b.transAttemptQueue = append(b.transAttemptQueue, cueAttemptQueueItem{id: cueID, at: now})
	b.compactAttemptQueue()
}

func (b *nativeSubtitleBridge) clearCueTranslationCooldown(cueID uint64) {
	delete(b.transAttempts, cueID)
	b.compactAttemptQueue()
}

func (b *nativeSubtitleBridge) recordCueTranslationError(loadReqID, subGen, transGen, cueID uint64, msg string) {
	if cueID == 0 || msg == "" {
		return
	}
	if b.transErrors == nil {
		b.transErrors = make(map[uint64]string)
	}
	if _, exists := b.transErrors[cueID]; !exists {
		for len(b.transErrors) >= maxCueTranslationErrors && b.transErrorHead < len(b.transErrorQueue) {
			oldID := b.transErrorQueue[b.transErrorHead]
			b.transErrorHead++
			delete(b.transErrors, oldID)
		}
		b.transErrorQueue = append(b.transErrorQueue, cueID)
	}
	b.transAttemptLoad = loadReqID
	b.transAttemptSub = subGen
	b.transAttemptGen = transGen
	b.transErrors[cueID] = msg
	b.compactErrorQueue()
}

func (b *nativeSubtitleBridge) clearCueTranslationError(cueID uint64) {
	delete(b.transErrors, cueID)
	b.compactErrorQueue()
}

func (b *nativeSubtitleBridge) forgetCueIDs(ids []uint64) {
	for _, id := range ids {
		delete(b.transAttempts, id)
		delete(b.transInFlight, id)
		delete(b.transErrors, id)
	}
	b.compactAttemptQueue()
	b.compactErrorQueue()
}

func (b *nativeSubtitleBridge) setLastActiveCueIDs(ids []uint64) {
	b.lastActiveIDs = append(b.lastActiveIDs[:0], ids...)
}

func (b *nativeSubtitleBridge) activeCueTranslationError(activeIDs []uint64) string {
	for _, id := range activeIDs {
		if msg := b.transErrors[id]; msg != "" {
			return msg
		}
	}
	return ""
}

// joinActiveSubtitleCues combines simultaneous active cues into display lines
// in deterministic order. When translationOnly is true ("仅译文" mode), each
// active cue uses its translation if present and falls back to its own original
// text while pending or failed so simultaneous dialogue never disappears.
func joinActiveSubtitleCues(cues []subtitle.Cue, indices []int, translationOnly bool) (origText, transText string) {
	if len(indices) == 0 {
		return "", ""
	}
	if len(indices) == 1 {
		c := cues[indices[0]]
		return c.Text, c.Translated
	}
	origParts := make([]string, 0, len(indices))
	transParts := make([]string, 0, len(indices))
	anyTranslated := false
	for _, idx := range indices {
		c := cues[idx]
		if c.Text != "" {
			origParts = append(origParts, c.Text)
		}
		switch {
		case c.Translated != "":
			anyTranslated = true
			transParts = append(transParts, c.Translated)
		case translationOnly && c.Text != "":
			transParts = append(transParts, c.Text)
		}
	}
	origText = strings.Join(origParts, "\n")
	if anyTranslated {
		transText = strings.Join(transParts, "\n")
	}
	return origText, transText
}

// An in-place append can extend the cached prefix. Trims and replacements reset
// the spatial indices, and the generation also catches edits with the same
// slice bounds. Per-cue translation state is keyed by stable cue ID and cleared
// only on track/generation resets.
func (b *nativeSubtitleBridge) bindCues(cues []subtitle.Cue, gen uint64) {
	var first *subtitle.Cue
	if len(cues) > 0 {
		first = &cues[0]
	}
	if b.gen != gen || b.first != first || b.length != len(cues) {
		b.gen, b.first, b.length = gen, first, len(cues)
		b.sortedIdx = nil
	}
}

func (b *nativeSubtitleBridge) Reset() {
	*b = nativeSubtitleBridge{}
}

func (ex *playerExtraState) allocSubCueIDs(n int) []uint64 {
	if n <= 0 {
		return nil
	}
	ids := make([]uint64, n)
	for i := range ids {
		ex.nextSubCueID++
		ids[i] = ex.nextSubCueID
	}
	return ids
}

func (ex *playerExtraState) ensureSubCueIDs(cues []subtitle.Cue) []uint64 {
	var first *subtitle.Cue
	if len(cues) > 0 {
		first = &cues[0]
	}
	if len(ex.subCueIDs) == len(cues) && ex.subCueIDsFirst == first {
		return ex.subCueIDs
	}
	ex.subCueIDs = ex.allocSubCueIDs(len(cues))
	ex.subCueIDsFirst = first
	return ex.subCueIDs
}

func (ex *playerExtraState) setSubCueIDs(cues []subtitle.Cue, ids []uint64) {
	var first *subtitle.Cue
	if len(cues) > 0 {
		first = &cues[0]
	}
	ex.subCueIDs = ids
	ex.subCueIDsFirst = first
}

// findCueIndexByID locates the cue carrying cueID inside cues/ids, using
// hintIdx and cueStart as fast paths before falling back to a scan. It returns
// -1 when the cue was trimmed or replaced.
func findCueIndexByID(cues []subtitle.Cue, ids []uint64, hintIdx int, cueID uint64, cueStart time.Duration) int {
	if cueID == 0 || len(ids) != len(cues) {
		return -1
	}
	if hintIdx >= 0 && hintIdx < len(ids) && ids[hintIdx] == cueID {
		return hintIdx
	}
	i := sort.Search(len(cues), func(i int) bool { return cues[i].Start >= cueStart })
	for ; i < len(cues) && cues[i].Start == cueStart; i++ {
		if ids[i] == cueID {
			return i
		}
	}
	for i := range ids {
		if ids[i] == cueID {
			return i
		}
	}
	return -1
}

func (a *app) replacePlayerSubtitleCues(cues []subtitle.Cue) {
	a.player.subCues = cues
	ex := a.playerExtra()
	ex.subCuesGen++
	ex.setSubCueIDs(cues, ex.allocSubCueIDs(len(cues)))
	ex.nativeSubBridge.Reset()
}

// cueTranslationEnabled reports whether cue-based captions (an external
// sidecar file or an extracted embedded track) are translated: always in the
// bilingual AI mode, and in the plain track mode when Settings turned
// translation on.
func (a *app) cueTranslationEnabled() bool {
	return a.player.subtitleMode == 3 || (a.player.subtitleMode == 1 && a.settings.enableSubTranslation)
}

// Embedded-track extraction emits one cue at a time. Publishing each cue as
// its own UI dispatch repainted the player once per cue (thousands of times
// for a feature-length track); the batcher coalesces them.
const (
	embeddedCueBatchInterval = 150 * time.Millisecond
	embeddedCueBatchSize     = 32
)

// embeddedCueBatcher buffers extracted cues and publishes them in batches of
// embeddedCueBatchSize, or embeddedCueBatchInterval after the first buffered
// cue, whichever comes first. flush publishes the remainder (call it at EOF);
// stop drops anything left and disarms the timer.
type embeddedCueBatcher struct {
	mu        sync.Mutex
	publishMu sync.Mutex
	pending   []subtitle.Cue
	timer     *time.Timer
	stopped   bool
	publish   func([]subtitle.Cue)
}

func newEmbeddedCueBatcher(publish func([]subtitle.Cue)) *embeddedCueBatcher {
	return &embeddedCueBatcher{publish: publish}
}

func (b *embeddedCueBatcher) add(cue subtitle.Cue) {
	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()
		return
	}
	b.pending = append(b.pending, cue)
	flushNow := len(b.pending) >= embeddedCueBatchSize
	if !flushNow && b.timer == nil {
		b.timer = time.AfterFunc(embeddedCueBatchInterval, b.flush)
	}
	b.mu.Unlock()
	if flushNow {
		b.flush()
	}
}

func (b *embeddedCueBatcher) flush() {
	// Serialize take+publish so a size-triggered batch from add() can never
	// overtake an in-flight timer flush and reverse equal-start cue precedence.
	b.publishMu.Lock()
	defer b.publishMu.Unlock()
	b.mu.Lock()
	var batch []subtitle.Cue
	if !b.stopped {
		batch = b.takeLocked()
	}
	b.mu.Unlock()
	if len(batch) > 0 {
		b.publish(batch)
	}
}

func (b *embeddedCueBatcher) stop() {
	b.mu.Lock()
	b.stopped = true
	b.pending = nil
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
	b.mu.Unlock()
}

func (b *embeddedCueBatcher) takeLocked() []subtitle.Cue {
	batch := b.pending
	b.pending = nil
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
	return batch
}

// mergeSortedCuesWithIDs inserts batch (with its parallel stable IDs) into the
// Start-sorted cues/ids slices and returns the stably sorted results.
// Extraction usually delivers in order, so the common case is a plain append;
// an out-of-order batch (interleaved demuxing) is merged while preserving
// every existing cue's stable ID.
func mergeSortedCuesWithIDs(cues []subtitle.Cue, ids []uint64, batch []subtitle.Cue, batchIDs []uint64) ([]subtitle.Cue, []uint64) {
	if len(batch) == 0 {
		return cues, ids
	}
	type indexedCue struct {
		cue subtitle.Cue
		id  uint64
	}
	needSort := false
	for i := 1; i < len(batch); i++ {
		if batch[i].Start < batch[i-1].Start {
			needSort = true
			break
		}
	}
	if needSort {
		paired := make([]indexedCue, len(batch))
		for i := range batch {
			paired[i] = indexedCue{cue: batch[i], id: batchIDs[i]}
		}
		slices.SortStableFunc(paired, func(x, y indexedCue) int { return cmp.Compare(x.cue.Start, y.cue.Start) })
		for i, p := range paired {
			batch[i] = p.cue
			batchIDs[i] = p.id
		}
	}
	if len(cues) == 0 || cues[len(cues)-1].Start <= batch[0].Start {
		return append(cues, batch...), append(ids, batchIDs...)
	}
	outCues := make([]subtitle.Cue, 0, len(cues)+len(batch))
	outIDs := make([]uint64, 0, len(ids)+len(batchIDs))
	i, j := 0, 0
	for i < len(cues) && j < len(batch) {
		if batch[j].Start < cues[i].Start {
			outCues = append(outCues, batch[j])
			outIDs = append(outIDs, batchIDs[j])
			j++
		} else {
			outCues = append(outCues, cues[i])
			outIDs = append(outIDs, ids[i])
			i++
		}
	}
	outCues = append(outCues, cues[i:]...)
	outIDs = append(outIDs, ids[i:]...)
	outCues = append(outCues, batch[j:]...)
	outIDs = append(outIDs, batchIDs[j:]...)
	return outCues, outIDs
}

// applyEmbeddedCueBatch publishes one extraction batch on the UI thread,
// rejecting batches from a superseded load or subtitle generation. Surviving
// cues retain their stable IDs across merges, reallocations, and rolling trims.
func (a *app) applyEmbeddedCueBatch(reqID, subGen uint64, batch []subtitle.Cue) {
	if a.player.loadReqID != reqID || a.player.subGen != subGen || len(batch) == 0 {
		return
	}
	ex := a.playerExtra()
	previous := a.player.subCues
	prevIDs := ex.ensureSubCueIDs(previous)
	batchCopy := slices.Clone(batch)
	batchIDs := ex.allocSubCueIDs(len(batchCopy))
	cues, ids := mergeSortedCuesWithIDs(previous, prevIDs, batchCopy, batchIDs)
	const liveCueLimit = 1024
	rolling := !a.isCurrentMediaFinite(0)
	if lb := a.player.lookback; lb != nil {
		rolling = !lb.IsFinite(time.Now())
	}
	switch {
	case len(cues) > liveCueLimit && rolling:
		drop := len(cues) - liveCueLimit
		droppedIDs := slices.Clone(ids[:drop])
		cues = slices.Delete(cues, 0, drop)
		ids = slices.Delete(ids, 0, drop)
		a.player.subCues = cues
		ex.subCuesGen++
		ex.setSubCueIDs(cues, ids)
		ex.nativeSubBridge.invalidateIndices()
		ex.nativeSubBridge.forgetCueIDs(droppedIDs)
	case len(previous) == 0 || &previous[0] != &cues[0]:
		a.player.subCues = cues
		ex.subCuesGen++
		ex.setSubCueIDs(cues, ids)
		ex.nativeSubBridge.invalidateIndices()
	default:
		a.player.subCues = cues
		ex.subCuesGen++
		ex.setSubCueIDs(cues, ids)
	}
	a.player.subStatus = fmt.Sprintf(a.trPlayer("已载入内嵌字幕（%d 条）"), len(a.player.subCues))
	// The Go overlay renders these cues now. A late batch can arrive after a
	// zero-cue EOF restore already put the engine back on its own track (the
	// restore decision is made off the UI thread), which would leave both
	// renderers drawing captions at once; hide the engine track again.
	if a.cueTranslationEnabled() {
		if surf := a.activeNativeSurface(); surf != nil && a.anyNativeSubtitleTrackSelected() {
			applyLiveSubtitleTrack(surf, subtitleTrackOffID)
		}
	}
}
