package browser

import (
	"strconv"
	"testing"
)

// Wave-4 Lane O1E: the fourth review pass over the sniffer's frame ownership.
//
//  1. The dedup key, collector owner identity and suppression keys all omitted the preload's
//     frame registration token. Two captures of one public URL, frame ID and epoch from different
//     registrations (and therefore different verified origins) collapsed into one, so the second
//     registration's context was silently dropped.
//  2. At the owner cap a top-frame markup hint could evict the selected confirmed owner and clear
//     the companion track its verified scope had validated.
//  3. At the cap an untagged observation (top:false, no frame) matched the verified top-frame
//     owner on the empty frame ID and overwrote it; retiring an unrelated iframe then recomputed
//     the selection and dropped the top-frame companion audio.

// TestWave4LaneO1ESameFrameEpochRegistrationsSurviveStreams feeds Streams two captures of the
// same public URL, frame ID and epoch from two registrations with distinct tokens and distinct
// verified origins. Both must survive with their own origin, companion and policy; the collector
// must keep them as two owners, and retiring one registration must not disturb the other.
func TestWave4LaneO1ESameFrameEpochRegistrationsSurviveStreams(t *testing.T) {
	const page = "https://video.example/watch"
	const video = "https://cdn.example/video.m3u8"
	const firstAudio = "https://audio-a.example/a.m4s"
	const secondAudio = "https://audio-b.example/b.m4s"
	const firstOrigin = "https://a.example"
	const secondOrigin = "https://b.example"
	record := `{"__kankanPage":{"href":"https://video.example/watch","epoch":1,"document":"doc"}}`
	firstItem := `{"url":"` + video + `","mime":"application/vnd.apple.mpegurl","audioURL":"` + firstAudio +
		`","frame":"f1","epoch":1,"frameOrigin":"` + firstOrigin + `","frameReg":1,"href":"` + firstOrigin + `/player"}`
	secondItem := `{"url":"` + video + `","mime":"application/vnd.apple.mpegurl","audioURL":"` + secondAudio +
		`","frame":"f1","epoch":1,"frameOrigin":"` + secondOrigin + `","frameReg":2,"href":"` + secondOrigin + `/player","refPolicy":"origin"}`

	streams := ParseSnifferDrain(`[`+firstItem+`,`+secondItem+`,`+record+`]`).Streams(page, "", "")
	if len(streams) != 2 {
		t.Fatalf("streams = %+v, want both registrations' captures", streams)
	}
	byOrigin := make(map[string]SniffedStream, len(streams))
	for _, stream := range streams {
		byOrigin[stream.frameOrigin] = stream
	}
	first, ok := byOrigin[firstOrigin]
	if !ok {
		t.Fatalf("streams = %+v, want the first registration's origin", streams)
	}
	second, ok := byOrigin[secondOrigin]
	if !ok {
		t.Fatalf("streams = %+v, want the second registration's origin", streams)
	}
	if first.frameReg != 1 || second.frameReg != 2 {
		t.Errorf("registration tokens = %d / %d, want 1 / 2", first.frameReg, second.frameReg)
	}
	if first.AudioURL != firstAudio || second.AudioURL != secondAudio {
		t.Errorf("companions = %q / %q, want each registration's own", first.AudioURL, second.AudioURL)
	}
	if first.Referer != firstOrigin+"/" || second.Referer != secondOrigin+"/" {
		t.Errorf("referers = %q / %q, want each registration's own origin", first.Referer, second.Referer)
	}
	if first.refPolicy != "" || second.refPolicy != "origin" {
		t.Errorf("referrer policies = %q / %q, want each registration's own", first.refPolicy, second.refPolicy)
	}
	if referer, audio := first.PlaybackContext(); referer != firstOrigin+"/" || audio != firstAudio {
		t.Errorf("first PlaybackContext = %q, %q, want its own context", referer, audio)
	}
	if referer, audio := second.PlaybackContext(); referer != secondOrigin+"/" || audio != secondAudio {
		t.Errorf("second PlaybackContext = %q, %q, want its own context", referer, audio)
	}

	// The collector owns one entry per URL, but each registration keeps its own owner slot and
	// suppression key: the first registration's selected context must survive the second's and
	// must not be re-selected when only the second is retired.
	c := NewStreamCollector()
	for _, stream := range streams {
		c.Add(stream)
	}
	if got := len(c.owners[0]); got != 2 {
		t.Fatalf("owner slots = %d, want one per registration", got)
	}
	stored := c.List()
	if len(stored) != 1 {
		t.Fatalf("collector holds %d streams, want 1", len(stored))
	}
	if stored[0].frameOrigin != firstOrigin || stored[0].AudioURL != firstAudio || stored[0].Referer != firstOrigin+"/" {
		t.Fatalf("selected stream = %+v, want the first registration's context", stored[0])
	}
	if removed := c.blockStream(captureKey(canonicalStreamKey(video), second)); removed {
		t.Error("retiring the second registration changed the selected stream")
	}
	if got := len(c.owners[0]); got != 1 {
		t.Fatalf("owner slots after retiring the second registration = %d, want 1", got)
	}
	stored = c.List()
	if len(stored) != 1 || stored[0].frameOrigin != firstOrigin || stored[0].AudioURL != firstAudio {
		t.Fatalf("retiring the second registration disturbed the first: %+v", stored)
	}
}

// TestWave4LaneO1ETopMarkupHintCannotEvictSelectedOwnerAtCap fills every owner slot of one URL
// with verified iframe captures, owner #0 selected and carrying the LAN companion audio, then
// adds a top-frame markup hint for the same URL. The hint is not a capture and may not take the
// selected owner's slot, so owner #0 and its companion audio survive intact.
func TestWave4LaneO1ETopMarkupHintCannotEvictSelectedOwnerAtCap(t *testing.T) {
	const page = "http://192.168.1.10/ui"
	const video = "https://cdn.example/video.m3u8"
	const lanAudio = "http://192.168.1.30/audio.m4s"
	const frameOrigin = "http://192.168.1.20"

	c := NewStreamCollector()
	if !c.Add(collectorOwner(video, "f0", lanAudio, frameOrigin, false)) {
		t.Fatal("collector dropped the first verified owner")
	}
	for i := 1; i < maxStreamFrameOwners; i++ {
		c.Add(collectorOwner(video, "f"+strconv.Itoa(i), "", frameOrigin, false))
	}
	if got := len(c.owners[0]); got != maxStreamFrameOwners {
		t.Fatalf("owner slots = %d, want the cap %d", got, maxStreamFrameOwners)
	}

	hintPayload := `[{"url":"` + video + `","mime":"application/vnd.apple.mpegurl","source":"media.hint","top":true,"epoch":1},` +
		`{"__kankanPage":{"href":"` + page + `","epoch":1,"document":"doc"}}]`
	hint := ParseSniffedJSON(hintPayload, page, "", "")
	if len(hint) != 1 || !hint[0].topFrame || !hint[0].hint || hint[0].AudioURL != "" {
		t.Fatalf("top-frame markup hint = %+v, want a hint without companion audio", hint)
	}
	if c.Add(hint[0]) {
		t.Error("top-frame markup hint changed the selected stream")
	}
	stored := c.List()
	if len(stored) != 1 {
		t.Fatalf("collector holds %d streams, want 1", len(stored))
	}
	if stored[0].topFrame || stored[0].hint {
		t.Fatalf("markup hint took ownership: %+v", stored[0])
	}
	if stored[0].AudioURL != lanAudio || stored[0].frameOrigin != frameOrigin {
		t.Fatalf("markup hint cleared the confirmed context: %+v", stored[0])
	}
	if referer, audio := stored[0].PlaybackContext(); referer != frameOrigin+"/" || audio != lanAudio {
		t.Errorf("PlaybackContext = %q, %q, want the confirmed owner's context", referer, audio)
	}
	if len(c.owners[0]) != maxStreamFrameOwners || c.owners[0][0].frame != "f0" || c.owners[0][0].AudioURL != lanAudio {
		t.Fatalf("markup hint evicted the selected owner: %d owners, first %+v",
			len(c.owners[0]), c.owners[0][0])
	}
}

// TestWave4LaneO1EUntaggedCaptureCannotReplaceTopOwnerAtCap reproduces the fourth review's third
// sequence: a selected verified top-frame capture with companion audio, unrelated iframes filling
// the owner cap, then an untagged capture (top:false, no frame) with a higher epoch. The untagged
// capture must not overwrite the top owner on the empty frame ID, so retiring an unrelated iframe
// keeps the top-frame capture and its companion audio selected.
func TestWave4LaneO1EUntaggedCaptureCannotReplaceTopOwnerAtCap(t *testing.T) {
	const page = "http://192.168.1.10/ui"
	const video = "https://cdn.example/video.m3u8"
	const lanAudio = "http://192.168.1.30/audio.m4s"
	const frameOrigin = "http://192.168.1.20"

	top := SniffedStream{
		URL:         video,
		Format:      "hls",
		Kind:        StreamPrimary,
		Referer:     "http://192.168.1.10/",
		AudioURL:    lanAudio,
		pageOrigin:  "http://192.168.1.10",
		topFrame:    true,
		frameEpoch:  1,
		frameOrigin: "http://192.168.1.10",
	}
	c := NewStreamCollector()
	if !c.Add(top) {
		t.Fatal("collector dropped the verified top-frame capture")
	}
	for i := 1; i < maxStreamFrameOwners; i++ {
		c.Add(collectorOwner(video, "f"+strconv.Itoa(i), "", frameOrigin, false))
	}
	if got := len(c.owners[0]); got != maxStreamFrameOwners {
		t.Fatalf("owner slots = %d, want the cap %d", got, maxStreamFrameOwners)
	}
	if !c.owners[0][0].topFrame {
		t.Fatalf("first owner = %+v, want the top-frame capture", c.owners[0][0])
	}

	// The higher epoch is the trap: before the registration was part of the owner identity, the
	// empty frame ID matched the top owner and this replaced it outright.
	untagged := SniffedStream{
		URL:             video,
		Format:          "hls",
		Kind:            StreamPrimary,
		Referer:         "http://192.168.1.10/",
		pageOrigin:      "http://192.168.1.10",
		frameEpoch:      2,
		unverifiedFrame: true,
	}
	if c.Add(untagged) {
		t.Error("untagged capture changed the selected stream")
	}
	if !c.owners[0][0].topFrame || c.owners[0][0].frameEpoch != 1 {
		t.Fatalf("untagged capture replaced the top owner: %+v", c.owners[0][0])
	}
	if c.owners[0][0].AudioURL != lanAudio || c.owners[0][0].frameOrigin != "http://192.168.1.10" {
		t.Fatalf("untagged capture cleared the top owner's context: %+v", c.owners[0][0])
	}

	// Retiring an unrelated iframe must not force a re-selection that drops the top companion.
	c.RetireFrameEpochs(map[string]uint64{"f1": 2})
	stored := c.List()
	if len(stored) != 1 {
		t.Fatalf("collector holds %d streams, want 1", len(stored))
	}
	if !stored[0].topFrame || stored[0].frameOrigin != "http://192.168.1.10" || stored[0].unverifiedFrame {
		t.Fatalf("retiring an iframe changed the top-frame provenance: %+v", stored[0])
	}
	if stored[0].AudioURL != lanAudio {
		t.Fatalf("retiring an iframe dropped the top-frame companion: %+v", stored[0])
	}
	if referer, audio := stored[0].PlaybackContext(); referer != "http://192.168.1.10/" || audio != lanAudio {
		t.Errorf("PlaybackContext = %q, %q, want the top-frame context", referer, audio)
	}
}
