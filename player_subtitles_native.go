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
		choices = append(choices, subtitleTrackChoice{
			Kind:     subtitleTrackEmbedded,
			Label:    nativeSubtitleTrackLabel(trk),
			Language: strings.TrimSpace(trk.Language),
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

// nativeSubtitleTrackLabel formats an embedded track's own metadata as
// "name · LANGUAGE · CODEC". It returns "" when the engine reported nothing,
// letting MenuLabel apply the localized fallback.
func nativeSubtitleTrackLabel(trk player.BackendTrack) string {
	parts := make([]string, 0, 3)
	if name := strings.TrimSpace(trk.Name); name != "" {
		parts = append(parts, name)
	}
	if lang := strings.TrimSpace(trk.Language); lang != "" && !strings.EqualFold(lang, "und") {
		parts = append(parts, strings.ToUpper(lang))
	}
	if codec := strings.TrimSpace(trk.Codec); codec != "" {
		parts = append(parts, strings.ToUpper(codec))
	}
	return strings.Join(parts, " · ")
}

// nativeSubtitleBridge adapts a mutable cue slice to the immutable
// subtitle.LiveCueIndex the render loop reads. The index is rebuilt lazily and
// only when the cue slice's backing pointer or length changes, so the steady
// state is a plain O(log N) read that takes no locks.
//
// It must be called from one goroutine at a time (the render loop); the cache
// is rebuilt in place on the calling goroutine.
type nativeSubtitleBridge struct {
	idx    *subtitle.LiveCueIndex
	first  *subtitle.Cue // backing pointer of the cached slice; nil when empty
	length int
}

// ActiveCue returns the cue visible at pos with the subtitle delay applied,
// together with its index in cues, so the native render branch can read the
// cue's Translated text and trigger a lazy bilingual translation for exactly
// the cue the sidecar branch would translate.
//
// It picks the most recently started active cue, matching
// subtitle.CueAtSorted and therefore the sidecar branch's choice. nextChange /
// hasNext come from the same live index ActiveText uses, so the caller can hold
// the overlay until the next text change instead of polling.
//
// cue is the zero value and idx is -1 when no cue is active; nextChange /
// hasNext are still filled in so the caller can schedule the appearance of the
// next cue. cues must be ordered by Start (parsers, sidecar loading and
// embedded extraction all produce sorted slices); the lookup is O(log N).
func (b *nativeSubtitleBridge) ActiveCue(cues []subtitle.Cue, pos time.Duration, offsetMs int64) (idx int, cue subtitle.Cue, nextChange time.Duration, hasNext bool, found bool) {
	idx = -1
	if index := b.cueIndex(cues); index.Len() > 0 {
		nextChange, hasNext = index.NextChangeAfter(pos, int(offsetMs))
	}
	t := nativeSubtitleOffsetTime(pos, offsetMs)
	cueIdx := nativeSubtitleCueIndexAt(cues, t)
	if cueIdx < 0 {
		return idx, subtitle.Cue{}, nextChange, hasNext, false
	}
	return cueIdx, cues[cueIdx], nextChange, hasNext, true
}

// ActiveText returns the caption text visible at pos with the user's subtitle
// delay applied, plus the next position after pos at which that text changes.
// The caller keeps the current overlay until nextChange and schedules a
// repaint there instead of polling; hasNext is false when the text never
// changes again.
func (b *nativeSubtitleBridge) ActiveText(cues []subtitle.Cue, pos time.Duration, offsetMs int) (text string, nextChange time.Duration, hasNext bool) {
	idx := b.cueIndex(cues)
	if idx.Len() == 0 {
		return "", 0, false
	}
	text = idx.ActiveText(pos, offsetMs)
	nextChange, hasNext = idx.NextChangeAfter(pos, offsetMs)
	return text, nextChange, hasNext
}

// nativeSubtitleCueIndexAt returns the index of the most recently started cue
// active at t, or -1. It mirrors subtitle.CueAtSorted so both render branches
// pick the same cue, and returns an index instead of a pointer so the caller
// can write back cues[idx].Translated.
func nativeSubtitleCueIndexAt(cues []subtitle.Cue, t time.Duration) int {
	hi := sort.Search(len(cues), func(i int) bool { return cues[i].Start > t })
	for hi > 0 {
		start := cues[hi-1].Start
		lo := hi - 1
		for lo > 0 && cues[lo-1].Start == start {
			lo--
		}
		for i := lo; i < hi; i++ {
			if t < cues[i].End {
				return i
			}
		}
		hi = lo
	}
	return -1
}

// nativeSubtitleOffsetTime applies a millisecond subtitle delay to pos with
// saturating arithmetic, so a pathological delay cannot wrap around to a
// negative timeline position.
func nativeSubtitleOffsetTime(pos time.Duration, offsetMs int64) time.Duration {
	offset := offsetMs
	if offset > math.MaxInt64/int64(time.Millisecond) {
		offset = math.MaxInt64 / int64(time.Millisecond)
	} else if offset < math.MinInt64/int64(time.Millisecond) {
		offset = math.MinInt64 / int64(time.Millisecond)
	}
	sum := pos + time.Duration(offset)*time.Millisecond
	switch {
	case offset > 0 && sum < pos:
		return math.MaxInt64
	case offset < 0 && sum > pos:
		return math.MinInt64
	}
	return sum
}

// cueIndex returns the cached index, rebuilding it when cues now refers to a
// different backing array or has a different length. In-place cue text edits
// are not detected; the live translation path only writes Translated, which
// ActiveText ignores.
func (b *nativeSubtitleBridge) cueIndex(cues []subtitle.Cue) *subtitle.LiveCueIndex {
	var first *subtitle.Cue
	if len(cues) > 0 {
		first = &cues[0]
	}
	if b.idx == nil || b.first != first || b.length != len(cues) {
		b.idx = subtitle.NewLiveCueIndex(cues)
		b.first = first
		b.length = len(cues)
	}
	return b.idx
}

// Reset drops the cached index so a stopped subtitle track does not stay
// pinned through the bridge.
func (b *nativeSubtitleBridge) Reset() {
	b.idx = nil
	b.first = nil
	b.length = 0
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
	mu      sync.Mutex
	pending []subtitle.Cue
	timer   *time.Timer
	stopped bool
	publish func([]subtitle.Cue)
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
	var batch []subtitle.Cue
	if len(b.pending) >= embeddedCueBatchSize {
		batch = b.takeLocked()
	} else if b.timer == nil {
		b.timer = time.AfterFunc(embeddedCueBatchInterval, b.flush)
	}
	b.mu.Unlock()
	if len(batch) > 0 {
		b.publish(batch)
	}
}

func (b *embeddedCueBatcher) flush() {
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
	a.player.subCues = mergeSortedCues(a.player.subCues, batch)
	a.player.subStatus = fmt.Sprintf(a.trPlayer("已载入内嵌字幕（%d 条）"), len(a.player.subCues))
}
