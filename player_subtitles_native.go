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
	"strconv"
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

// subtitleTrackKind classifies one entry of the unified subtitle track menu.
type subtitleTrackKind uint8

const (
	subtitleTrackOff subtitleTrackKind = iota
	subtitleTrackEmbedded
	subtitleTrackSidecar
)

// subtitleTrackChoice is one row of the player's subtitle menu. It unifies the
// backend-reported embedded tracks and the loaded external sidecar file so the
// menu renders and dispatches from a single list.
type subtitleTrackChoice struct {
	Kind subtitleTrackKind
	// Label is the track's own name / language / codec joined for display. It
	// is empty when the engine reported no metadata; MenuLabel then supplies a
	// localized fallback.
	Label    string
	Language string
	Codec    string
	// TrackID is the native backend track id for
	// PlaybackBackend.SelectSubtitleTrack. Off and sidecar choices carry
	// subtitleTrackOffID so no embedded track is shown.
	TrackID int
	// EmbedIdx is the index into the embedded track slice, which is also the
	// stream ordinal the ffmpeg extraction path uses. It is -1 for Off and
	// sidecar choices.
	EmbedIdx int
	// Selected mirrors the backend's current selection flag. Off and sidecar
	// choices leave it false: whether they are active depends on the subtitle
	// mode, which the caller owns.
	Selected bool
}

// MenuLabel returns the text to render for the choice. A track with its own
// metadata keeps that label untouched; otherwise the fallback wording is
// translated with tr. A nil tr yields the Simplified Chinese base strings.
func (c subtitleTrackChoice) MenuLabel(tr func(string) string) string {
	if c.Label != "" {
		return c.Label
	}
	if tr == nil {
		tr = func(s string) string { return s }
	}
	switch c.Kind {
	case subtitleTrackOff:
		return tr("关闭字幕")
	case subtitleTrackSidecar:
		return tr("外挂字幕")
	case subtitleTrackEmbedded:
		return tr("内嵌字幕") + " #" + strconv.Itoa(c.EmbedIdx+1)
	}
	return ""
}

// mergeSubtitleTrackOptions builds the unified subtitle menu list: an Off
// entry, one entry per embedded native track in backend order, and the
// external sidecar track when sidecarLabel is non-empty.
func mergeSubtitleTrackOptions(embedded []player.BackendTrack, sidecarLabel string) []subtitleTrackChoice {
	choices := make([]subtitleTrackChoice, 0, len(embedded)+2)
	choices = append(choices, subtitleTrackChoice{
		Kind:     subtitleTrackOff,
		TrackID:  subtitleTrackOffID,
		EmbedIdx: -1,
	})
	for i, trk := range embedded {
		// Keep the locale-independent metadata used by these track choices.
		rawLanguage := strings.TrimSpace(trk.Language)
		languageLabel := strings.ToUpper(rawLanguage)
		if strings.EqualFold(rawLanguage, "und") {
			languageLabel = ""
		}
		choices = append(choices, subtitleTrackChoice{
			Kind:     subtitleTrackEmbedded,
			Label:    subtitleTrackMetadataLabel(trk.Name, languageLabel, trk.Codec),
			Language: rawLanguage,
			Codec:    strings.TrimSpace(trk.Codec),
			TrackID:  trk.ID,
			EmbedIdx: i,
			Selected: trk.Selected,
		})
	}
	if label := strings.TrimSpace(sidecarLabel); label != "" {
		choices = append(choices, subtitleTrackChoice{
			Kind:     subtitleTrackSidecar,
			Label:    label,
			TrackID:  subtitleTrackOffID,
			EmbedIdx: -1,
		})
	}
	return choices
}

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

// nativeSubtitleBridge caches timing information on the UI thread. Cues are
// sorted by start time. Translation updates only change their Translated field.
type nativeSubtitleBridge struct {
	idx       *subtitle.LiveCueIndex
	sortedIdx *subtitle.SortedCueIndex
	gen       uint64
	first     *subtitle.Cue
	length    int
	maxEnd    []time.Duration // latest end among cues through each index
}

// ActiveCue reports the most recently started active cue and the next instant
// its identity can change. Even consecutive cues with matching original text
// can have different translations. Equal starts retain input order.
func (b *nativeSubtitleBridge) ActiveCue(cues []subtitle.Cue, gen uint64, pos time.Duration, offsetMs int64) (idx int, cue subtitle.Cue, nextChange time.Duration, hasNext bool, found bool) {
	b.bindCues(cues, gen)
	if len(b.maxEnd) != len(cues) {
		b.maxEnd = slices.Grow(b.maxEnd, len(cues)-len(b.maxEnd))
		for i := len(b.maxEnd); i < len(cues); i++ {
			end := cues[i].End
			if i > 0 {
				end = max(end, b.maxEnd[i-1])
			}
			b.maxEnd = append(b.maxEnd, end)
		}
	}
	offsetMs = min(max(offsetMs, math.MinInt64/int64(time.Millisecond)), math.MaxInt64/int64(time.Millisecond))
	t := nativeSubtitleOffsetTime(pos, -offsetMs)
	hi := sort.Search(len(cues), func(i int) bool { return cues[i].Start > t })
	idx = -1
	if hi < len(cues) {
		nextChange, hasNext = cues[hi].Start, true
	}
	// Stop at the first expired prefix, including on frames in a caption gap.
	for i := hi - 1; i >= 0 && b.maxEnd[i] > t; i-- {
		if found && cues[i].Start != cue.Start {
			break
		}
		if t < cues[i].End {
			idx, cue, found = i, cues[i], true
		}
	}
	if found && (!hasNext || cue.End < nextChange) {
		nextChange, hasNext = cue.End, true
	}
	if hasNext {
		nextChange = nativeSubtitleOffsetTime(nextChange, offsetMs)
		hasNext = nextChange > pos
	}
	return
}

// ActiveText returns the caption text visible at pos with the user's subtitle
// delay applied, plus the next position after pos at which that text changes.
// The caller keeps the current overlay until nextChange and schedules a
// repaint there instead of polling; hasNext is false when the text never
// changes again.
func (b *nativeSubtitleBridge) ActiveText(cues []subtitle.Cue, gen uint64, pos time.Duration, offsetMs int) (text string, nextChange time.Duration, hasNext bool) {
	b.bindCues(cues, gen)
	if b.idx == nil {
		b.idx = subtitle.NewLiveCueIndex(cues)
	}
	idx := b.idx
	if idx.Len() == 0 {
		return "", 0, false
	}
	// LiveCueIndex adds a lookup offset. A positive playback delay looks back.
	lookupOffsetMs := -max(offsetMs, -math.MaxInt)
	text = idx.ActiveText(pos, lookupOffsetMs)
	nextChange, hasNext = idx.NextChangeAfter(pos, lookupOffsetMs)
	return text, nextChange, hasNext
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

// SortedCueAt returns the latest active cue at pos using a cached prefix-max-end
// index so dialogue gaps do not scan the preceding track.
func (b *nativeSubtitleBridge) SortedCueAt(cues []subtitle.Cue, gen uint64, pos time.Duration) *subtitle.Cue {
	b.bindCues(cues, gen)
	if len(cues) == 0 {
		return nil
	}
	if b.sortedIdx == nil {
		b.sortedIdx = subtitle.NewSortedCueIndex(cues)
	}
	return b.sortedIdx.At(pos)
}

// An in-place append can extend the cached prefix. Trims and replacements reset
// the bridge, and the generation also catches edits with the same slice bounds.
func (b *nativeSubtitleBridge) bindCues(cues []subtitle.Cue, gen uint64) {
	var first *subtitle.Cue
	if len(cues) > 0 {
		first = &cues[0]
	}
	if b.gen != gen || b.first != first || b.length != len(cues) {
		if b.first != first || len(cues) <= b.length {
			b.maxEnd = b.maxEnd[:0]
		}
		b.gen, b.first, b.length = gen, first, len(cues)
		b.idx, b.sortedIdx = nil, nil
	}
}

func (b *nativeSubtitleBridge) Reset() {
	*b = nativeSubtitleBridge{}
}

func (a *app) replacePlayerSubtitleCues(cues []subtitle.Cue) {
	a.player.subCues = cues
	ex := a.playerExtra()
	ex.subCuesGen++
	ex.nativeSubBridge.Reset()
}

// cueTranslationEnabled reports whether cue-based captions (an external
// sidecar file or an extracted embedded track) are translated: always in the
// bilingual AI mode, and in the plain track mode when Settings turned
// translation on.
func (a *app) cueTranslationEnabled() bool {
	return a.player.subtitleMode == 3 || (a.player.subtitleMode == 1 && a.settings.enableSubTranslation)
}

// subtitleCueIndex returns the index of the cue p points into cues, or -1. A
// binary search over Start narrows the candidates; an unsorted slice falls
// back to a linear identity scan.
func subtitleCueIndex(cues []subtitle.Cue, p *subtitle.Cue) int {
	if p == nil || len(cues) == 0 {
		return -1
	}
	lo := sort.Search(len(cues), func(i int) bool { return cues[i].Start >= p.Start })
	for i := lo; i < len(cues) && cues[i].Start == p.Start; i++ {
		if &cues[i] == p {
			return i
		}
	}
	for i := range cues {
		if &cues[i] == p {
			return i
		}
	}
	return -1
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

// mergeSortedCues inserts batch into the Start-sorted cues and returns the
// sorted result. Extraction usually delivers in order, so the common case is
// a plain append; an out-of-order batch (interleaved demuxing) is merged.
func mergeSortedCues(cues, batch []subtitle.Cue) []subtitle.Cue {
	if len(batch) == 0 {
		return cues
	}
	slices.SortStableFunc(batch, func(x, y subtitle.Cue) int { return cmp.Compare(x.Start, y.Start) })
	if len(cues) == 0 || cues[len(cues)-1].Start <= batch[0].Start {
		return append(cues, batch...)
	}
	out := make([]subtitle.Cue, 0, len(cues)+len(batch))
	i, j := 0, 0
	for i < len(cues) && j < len(batch) {
		if batch[j].Start < cues[i].Start {
			out = append(out, batch[j])
			j++
		} else {
			out = append(out, cues[i])
			i++
		}
	}
	out = append(out, cues[i:]...)
	return append(out, batch[j:]...)
}

// applyEmbeddedCueBatch publishes one extraction batch on the UI thread,
// rejecting batches from a superseded load or subtitle generation.
func (a *app) applyEmbeddedCueBatch(reqID, subGen uint64, batch []subtitle.Cue) {
	if a.player.loadReqID != reqID || a.player.subGen != subGen || len(batch) == 0 {
		return
	}
	previous := a.player.subCues
	cues := mergeSortedCues(previous, batch)
	const liveCueLimit = 1024
	rolling := !a.isCurrentMediaFinite(0)
	if lb := a.player.lookback; lb != nil {
		rolling = !lb.IsFinite(time.Now())
	}
	switch {
	case len(cues) > liveCueLimit && rolling:
		a.replacePlayerSubtitleCues(slices.Delete(cues, 0, len(cues)-liveCueLimit))
	case len(previous) == 0 || &previous[0] != &cues[0]:
		a.replacePlayerSubtitleCues(cues)
	default:
		a.player.subCues = cues
		a.playerExtra().subCuesGen++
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
