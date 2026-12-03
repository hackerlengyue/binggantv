package main

import (
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/player"
	"binggantv/internal/subtitle"
)

func nativeSubtitleTestCues() []subtitle.Cue {
	return []subtitle.Cue{
		{Start: 0, End: time.Second, Text: "one"},
		{Start: time.Second, End: 2 * time.Second, Text: "two"},
		{Start: 4 * time.Second, End: 6 * time.Second, Text: "four"},
	}
}

func TestSubtitleLiveEmbeddedCuesKeepRenderingAfterTrim(t *testing.T) {
	a := newTestAppWithStore(t)
	a.player.subtitleMode = 1
	a.player.subFromEmbedded = true
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeActive = true

	const limit = 1024
	a.player.subCues = make([]subtitle.Cue, 0, limit+1)
	batch := make([]subtitle.Cue, limit)
	for i := range batch {
		start := time.Duration(i) * time.Second
		batch[i] = subtitle.Cue{Start: start, End: start + time.Second, Text: "initial cue"}
	}
	publish := func(batch []subtitle.Cue) {
		a.applyEmbeddedCueBatch(a.player.loadReqID, a.player.subGen, batch)
	}
	publish(batch)
	first := &a.player.subCues[0]
	pos := batch[limit-1].Start
	view := ui.NewTester(func(c *ui.Context) { a.renderPlayerSubtitleOverlay(c, pos) }, 640, 420)
	if _, ok := view.Find("initial cue"); !ok {
		t.Fatal("initial cue did not render")
	}

	for _, label := range []string{"cue 1025", "cue 1026"} {
		pos += time.Second
		gen := a.playerExtra().subCuesGen
		publish([]subtitle.Cue{{Start: pos, End: pos + time.Second, Text: label}})
		if len(a.player.subCues) != limit || &a.player.subCues[0] != first {
			t.Fatal("test did not reuse the same backing array and length")
		}
		if got := a.playerExtra().subCuesGen; got != gen+1 {
			t.Fatalf("cue generation = %d, want %d", got, gen+1)
		}
		view.Frame()
		if _, ok := view.Find(label); !ok {
			t.Fatalf("%q missing after trim. Overlay texts: %v", label, view.Texts())
		}
	}
}

func TestSubtitleBridgeRebindsOnGenerationChange(t *testing.T) {
	cues := []subtitle.Cue{{Start: 0, End: time.Second, Text: "initial cue"}}
	var bridge nativeSubtitleBridge
	if _, _, _, _, found := bridge.ActiveCue(cues, 1, 0, 0); !found {
		t.Fatal("initial cue not found")
	}
	cues[0] = subtitle.Cue{Start: time.Second, End: 3 * time.Second, Text: "updated cue"}
	if _, cue, _, _, found := bridge.ActiveCue(cues, 2, 2*time.Second, 0); !found || cue != cues[0] {
		t.Fatalf("cue after generation change = %+v, found=%t", cue, found)
	}
}

func TestSubtitleNativeBridgeActiveTextAndNextChange(t *testing.T) {
	cues := nativeSubtitleTestCues()
	var b nativeSubtitleBridge

	cases := []struct {
		name        string
		pos         time.Duration
		offsetMs    int
		wantText    string
		wantNext    time.Duration
		wantHasNext bool
	}{
		{"inside first cue", 500 * time.Millisecond, 0, "one", time.Second, true},
		{"inside second cue", 1500 * time.Millisecond, 0, "two", 2 * time.Second, true},
		{"gap before third cue", 3 * time.Second, 0, "", 4 * time.Second, true},
		{"inside third cue", 5 * time.Second, 0, "four", 6 * time.Second, true},
		{"after last cue", 7 * time.Second, 0, "", 0, false},
		{"positive offset delays start", 4400 * time.Millisecond, 500, "", 4500 * time.Millisecond, true},
		{"positive offset delays end", 4500 * time.Millisecond, 500, "four", 6500 * time.Millisecond, true},
		{"negative offset advances start", 2500 * time.Millisecond, -1000, "", 3 * time.Second, true},
		{"negative offset advances end", 3 * time.Second, -1000, "four", 5 * time.Second, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text, next, has := b.ActiveText(cues, 0, tc.pos, tc.offsetMs)
			if text != tc.wantText {
				t.Fatalf("ActiveText(pos=%v, offset=%d) text = %q, want %q", tc.pos, tc.offsetMs, text, tc.wantText)
			}
			if has != tc.wantHasNext {
				t.Fatalf("ActiveText(pos=%v, offset=%d) hasNext = %v, want %v", tc.pos, tc.offsetMs, has, tc.wantHasNext)
			}
			if has && next != tc.wantNext {
				t.Fatalf("ActiveText(pos=%v, offset=%d) next = %v, want %v", tc.pos, tc.offsetMs, next, tc.wantNext)
			}
		})
	}
}

// TestNativeSubtitleBridgeNextChangeAfterPos runs one shared bridge across
// positions and checks every returned change instant is strictly after the
// queried position, so a caller may always schedule its timer without a guard.
func TestNativeSubtitleBridgeNextChangeAfterPos(t *testing.T) {
	cues := nativeSubtitleTestCues()
	var b nativeSubtitleBridge
	for _, pos := range []time.Duration{
		0, 250 * time.Millisecond, 900 * time.Millisecond, 1100 * time.Millisecond,
		2 * time.Second, 3999 * time.Millisecond, 4500 * time.Millisecond, 5900 * time.Millisecond,
	} {
		_, next, has := b.ActiveText(cues, 0, pos, 250)
		if has && next <= pos {
			t.Fatalf("pos %v: next change %v is not after pos", pos, next)
		}
	}
}

func TestNativeSubtitleBridgeCachesBySlice(t *testing.T) {
	cues := make([]subtitle.Cue, 0, 4)
	cues = append(cues,
		subtitle.Cue{Start: 0, End: time.Second, Text: "one"},
		subtitle.Cue{Start: time.Second, End: 2 * time.Second, Text: "two"},
	)
	var b nativeSubtitleBridge

	if text, _, _ := b.ActiveText(cues, 0, 500*time.Millisecond, 0); text != "one" {
		t.Fatalf("first lookup = %q, want %q", text, "one")
	}
	first := b.idx
	if first == nil {
		t.Fatal("bridge did not build an index")
	}
	if text, _, _ := b.ActiveText(cues, 0, 1500*time.Millisecond, 0); text != "two" {
		t.Fatalf("second lookup = %q, want %q", text, "two")
	}
	if b.idx != first {
		t.Fatal("index rebuilt although the cue slice was unchanged")
	}

	// Same backing array, longer length: the render loop appended a cue.
	grown := append(cues, subtitle.Cue{Start: 2 * time.Second, End: 3 * time.Second, Text: "three"})
	if &grown[0] != &cues[0] {
		t.Fatal("fixture bug: append must reuse the backing array")
	}
	if text, _, _ := b.ActiveText(grown, 0, 2500*time.Millisecond, 0); text != "three" {
		t.Fatalf("after append, lookup = %q, want %q", text, "three")
	}
	if b.idx == first {
		t.Fatal("index not rebuilt after the cue slice grew")
	}
	second := b.idx

	// Different backing array, same length: the sidecar file was replaced.
	replaced := make([]subtitle.Cue, len(grown))
	copy(replaced, grown)
	replaced[2].Text = "trois"
	if text, _, _ := b.ActiveText(replaced, 0, 2500*time.Millisecond, 0); text != "trois" {
		t.Fatalf("after replacement, lookup = %q, want %q", text, "trois")
	}
	if b.idx == second {
		t.Fatal("index not rebuilt for a different backing array")
	}

	// Re-selecting the original slice must rebuild again, not reuse the old text.
	if text, _, _ := b.ActiveText(grown, 0, 2500*time.Millisecond, 0); text != "three" {
		t.Fatalf("after going back, lookup = %q, want %q", text, "three")
	}
}

func TestNativeSubtitleBridgeEmptyCues(t *testing.T) {
	var b nativeSubtitleBridge
	text, next, has := b.ActiveText(nil, 0, time.Second, 500)
	if text != "" || next != 0 || has {
		t.Fatalf("empty cues = (%q, %v, %v), want (\"\", 0, false)", text, next, has)
	}
	first := b.idx
	if first == nil {
		t.Fatal("empty cue slice should still cache an (empty) index")
	}
	b.ActiveText(nil, 0, time.Second, 500)
	if b.idx != first {
		t.Fatal("empty cue slice rebuilt the index")
	}

	b.Reset()
	if b.idx != nil || b.first != nil || b.length != 0 {
		t.Fatal("Reset did not clear the cached index")
	}
	if text, _, _ := b.ActiveText(nativeSubtitleTestCues(), 0, 500*time.Millisecond, 0); text != "one" {
		t.Fatalf("lookup after Reset = %q, want %q", text, "one")
	}
}

// TestNativeSubtitleBridgeNoAllocs guards the render-loop contract: a warm
// bridge answering a single-line cue must not allocate.
func TestNativeSubtitleBridgeNoAllocs(t *testing.T) {
	cues := nativeSubtitleTestCues()
	var b nativeSubtitleBridge
	b.ActiveText(cues, 0, 500*time.Millisecond, 0) // build the index outside the measurement

	allocs := testing.AllocsPerRun(100, func() {
		if text, _, _ := b.ActiveText(cues, 0, 500*time.Millisecond, 0); text != "one" {
			t.Fatalf("lookup = %q, want %q", text, "one")
		}
	})
	if allocs != 0 {
		t.Fatalf("warm ActiveText allocated %v times per call, want 0", allocs)
	}
}

// TestNativeSubtitleBridgeActiveCue covers the render-loop helper FIX-6B uses
// to reach the active cue's Translated text: index, cue contents, scheduled
// next change and the no-cue cases, with the user's subtitle delay applied.
func TestNativeSubtitleBridgeActiveCue(t *testing.T) {
	cues := nativeSubtitleTestCues()
	cues[1].Translated = "二"
	var b nativeSubtitleBridge

	cases := []struct {
		name        string
		pos         time.Duration
		offsetMs    int64
		wantIdx     int
		wantText    string
		wantTrans   string
		wantNext    time.Duration
		wantHasNext bool
		wantFound   bool
	}{
		{"inside first cue", 500 * time.Millisecond, 0, 0, "one", "", time.Second, true, true},
		{"inside second cue carries the translation", 1500 * time.Millisecond, 0, 1, "two", "二", 2 * time.Second, true, true},
		{"gap keeps the next cue start", 3 * time.Second, 0, -1, "", "", 4 * time.Second, true, false},
		{"positive offset delays the next cue", 4400 * time.Millisecond, 500, -1, "", "", 4500 * time.Millisecond, true, false},
		{"positive offset shifts the whole cue", 4500 * time.Millisecond, 500, 2, "four", "", 6500 * time.Millisecond, true, true},
		{"negative offset advances the cue", 500 * time.Millisecond, -1000, 1, "two", "二", time.Second, true, true},
		{"after the last cue", 7 * time.Second, 0, -1, "", "", 0, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			idx, cue, next, has, found := b.ActiveCue(cues, 0, tc.pos, tc.offsetMs)
			if found != tc.wantFound || idx != tc.wantIdx {
				t.Fatalf("ActiveCue(pos=%v, offset=%d) = (idx %d, found %v), want (%d, %v)",
					tc.pos, tc.offsetMs, idx, found, tc.wantIdx, tc.wantFound)
			}
			if cue.Text != tc.wantText || cue.Translated != tc.wantTrans {
				t.Fatalf("cue = %+v, want text %q translated %q", cue, tc.wantText, tc.wantTrans)
			}
			if has != tc.wantHasNext {
				t.Fatalf("hasNext = %v, want %v", has, tc.wantHasNext)
			}
			if has && next != tc.wantNext {
				t.Fatalf("nextChange = %v, want %v", next, tc.wantNext)
			}
			if found && (idx < 0 || idx >= len(cues) || cues[idx] != cue) {
				t.Fatalf("idx %d does not address the returned cue in the caller's slice", idx)
			}
		})
	}

	// An empty track is a cheap miss with no scheduled change.
	if idx, cue, next, has, found := b.ActiveCue(nil, 0, time.Second, 0); found || idx != -1 || cue.Text != "" || has || next != 0 {
		t.Fatalf("empty cues = (idx %d, %+v, next %v, has %v, found %v), want a zero miss", idx, cue, next, has, found)
	}

	// Overlapping cues resolve to the most recently started one, matching the
	// sidecar branch's subtitle.CueAtSorted choice so bilingual translation
	// targets the same line in both paths.
	overlap := []subtitle.Cue{
		{Start: 0, End: 5 * time.Second, Text: "long"},
		{Start: time.Second, End: 2 * time.Second, Text: "short"},
	}
	if idx, cue, _, _, found := b.ActiveCue(overlap, 0, 1500*time.Millisecond, 0); !found || idx != 1 || cue.Text != "short" {
		t.Fatalf("overlap = (idx %d, %+v, found %v), want the later-started short cue", idx, cue, found)
	}

	// Saturating offsets never wrap the lookup timeline.
	if _, _, _, _, found := b.ActiveCue(cues, 0, 0, math.MaxInt64); found {
		t.Fatal("huge positive offset wrapped back into the cue range")
	}
	if _, _, _, _, found := b.ActiveCue(cues, 0, 0, math.MinInt64); found {
		t.Fatal("huge negative offset wrapped back into the cue range")
	}
}

func TestMergeSubtitleTrackOptionsUnifiesTracks(t *testing.T) {
	embedded := []player.BackendTrack{
		{ID: 2, Name: "English", Language: "eng", Codec: "subrip", Selected: true},
		{ID: 5, Language: "und", Codec: "ass"},
		{ID: 9},
	}
	got := mergeSubtitleTrackOptions(embedded, " movie.srt ")
	want := []subtitleTrackChoice{
		{Kind: subtitleTrackOff, TrackID: -1, EmbedIdx: -1},
		{Kind: subtitleTrackEmbedded, Label: "English · ENG · SUBRIP", Language: "eng", Codec: "subrip", TrackID: 2, EmbedIdx: 0, Selected: true},
		{Kind: subtitleTrackEmbedded, Label: "ASS", Language: "und", Codec: "ass", TrackID: 5, EmbedIdx: 1},
		{Kind: subtitleTrackEmbedded, TrackID: 9, EmbedIdx: 2},
		{Kind: subtitleTrackSidecar, Label: "movie.srt", TrackID: -1, EmbedIdx: -1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mergeSubtitleTrackOptions =\n%#v\nwant\n%#v", got, want)
	}

	noSidecar := mergeSubtitleTrackOptions(nil, "   ")
	if want := []subtitleTrackChoice{{Kind: subtitleTrackOff, TrackID: -1, EmbedIdx: -1}}; !reflect.DeepEqual(noSidecar, want) {
		t.Fatalf("mergeSubtitleTrackOptions(nil, blank) = %#v, want %#v", noSidecar, want)
	}
}

func TestMergeSubtitleTrackOptionsMenuLabel(t *testing.T) {
	bracket := func(s string) string { return "<" + s + ">" }

	choices := mergeSubtitleTrackOptions([]player.BackendTrack{
		{ID: 3, Name: "中文字幕", Language: "chi", Codec: "srt"},
		{ID: 4},
	}, "extra.ass")
	if got := choices[0].MenuLabel(bracket); got != "<关闭字幕>" {
		t.Fatalf("off label = %q, want translated fallback", got)
	}
	if got := choices[0].MenuLabel(nil); got != "关闭字幕" {
		t.Fatalf("off label with nil tr = %q, want %q", got, "关闭字幕")
	}
	if got := choices[1].MenuLabel(bracket); got != "中文字幕 · CHI · SRT" {
		t.Fatalf("metadata label = %q, want %q", got, "中文字幕 · CHI · SRT")
	}
	if got := choices[2].MenuLabel(bracket); got != "<内嵌字幕> #2" {
		t.Fatalf("bare embedded label = %q, want %q", got, "<内嵌字幕> #2")
	}
	if got := choices[3].MenuLabel(bracket); got != "extra.ass" {
		t.Fatalf("sidecar label = %q, want %q", got, "extra.ass")
	}
}

func TestNativeCaptionSchedulesRepeatedDialogueByCue(t *testing.T) {
	cues := []subtitle.Cue{
		{Start: 0, End: 3 * time.Second, Text: "Right", Translated: "Correct"},
		{Start: time.Second, End: 2 * time.Second, Text: "Right", Translated: "Turn right"},
	}
	var b nativeSubtitleBridge
	for _, tc := range []struct {
		pos, next   time.Duration
		translation string
	}{
		{0, time.Second, "Correct"},
		{time.Second, 2 * time.Second, "Turn right"},
		{2 * time.Second, 3 * time.Second, "Correct"},
	} {
		_, cue, next, has, found := b.ActiveCue(cues, 0, tc.pos, 0)
		if !found || !has || cue.Translated != tc.translation || next != tc.next {
			t.Errorf("at %v, translation=%q next=%v, want %q until %v", tc.pos, cue.Translated, next, tc.translation, tc.next)
		}
	}
}

func BenchmarkNativeCaptionLookup(b *testing.B) {
	cues := make([]subtitle.Cue, 10000)
	for i := range cues {
		start := time.Duration(i) * time.Second
		cues[i] = subtitle.Cue{Start: start, End: start + time.Second/2, Text: "caption"}
	}
	for _, tc := range []struct {
		name  string
		pos   time.Duration
		found bool
	}{
		{"Dialogue", 9900 * time.Second, true},
		{"Gap", 9900*time.Second + time.Second/2, false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var bridge nativeSubtitleBridge
			bridge.ActiveCue(cues, 0, tc.pos, 0)
			b.ReportAllocs()
			for b.Loop() {
				if _, _, _, _, found := bridge.ActiveCue(cues, 0, tc.pos, 0); found != tc.found {
					b.Fatal("unexpected caption")
				}
			}
		})
	}
}

func TestSubtitleStreamTargetReusesActiveNativeProxy(t *testing.T) {
	a, _, _ := round70TestApp(t, player.BackendSnapshot{State: "playing"})
	a.player.audioTrackIdx = 2
	const upstream = "https://example.test/watch.m3u8"
	const proxy = "http://127.0.0.1:8765/proxy/watch.m3u8"
	a.player.relaySess = &player.Session{RelayMode: "native-proxy", LocalURL: proxy}

	for _, forASR := range []bool{true, false} {
		target, ua, hdrs, proxyURL, track := a.currentSubtitleStreamTarget(upstream, forASR)
		if target != proxy || ua != "" || hdrs != nil || proxyURL != "" || track != 2 {
			t.Fatalf("ASR=%v target=%q UA=%q headers=%v proxy=%q track=%d", forASR, target, ua, hdrs, proxyURL, track)
		}
	}
	a.player.nativeActive = false
	if target, _, _, _, _ := a.currentSubtitleStreamTarget(upstream, true); target != upstream {
		t.Fatalf("inactive native proxy routed subtitles to %q", target)
	}
}
