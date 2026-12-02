package browser

import (
	"strconv"
	"testing"
)

// Wave-4 Lane O1D: the third review pass over the sniffer's playback-context provenance.
//
//  1. At the collector's owner cap an untagged observation (top:false with no frame ID) must
//     not displace a verified iframe owner: doing so recomputed the selected stream and dropped
//     the LAN companion track that owner's scope had validated. Unverified, non-selected owner
//     slots are still reusable, including for a tagged capture from a new frame route.
//  2. A top-frame markup hint ("media.hint") is not a capture. It may supersede an earlier hint,
//     but it must not promote itself over a confirmed iframe capture or clear that capture's
//     companion track. A confirmed top-frame capture still takes ownership.

// collectorOwner builds one observation of video for a collector cap fixture. A verified owner
// carries the browser-reported frame origin; the unverified one carries the explicit mark.
func collectorOwner(video, frame, audio, frameOrigin string, unverified bool) SniffedStream {
	return SniffedStream{
		URL:             video,
		Format:          "hls",
		Kind:            StreamPrimary,
		Referer:         "http://192.168.1.20/",
		AudioURL:        audio,
		pageOrigin:      "http://192.168.1.10",
		frame:           frame,
		frameEpoch:      1,
		frameOrigin:     frameOrigin,
		unverifiedFrame: unverified,
	}
}

// TestWave4LaneO1DUntaggedCaptureCannotEvictVerifiedOwnerAtCap fills every owner slot of one URL
// with verified iframe captures, owner #0 carrying the LAN companion audio that selects it, then
// adds an untagged observation (top:false, no frame). The untagged observation may improve the
// stream's classification but must not take an owner slot from a verified capture, so owner #0
// and its companion audio survive.
func TestWave4LaneO1DUntaggedCaptureCannotEvictVerifiedOwnerAtCap(t *testing.T) {
	const video = "https://cdn.example/video.m3u8"
	const lanAudio = "http://192.168.1.30/audio.m4s"
	const frameOrigin = "http://192.168.1.20"

	c := NewStreamCollector()
	if !c.Add(collectorOwner(video, "f0", lanAudio, frameOrigin, false)) {
		t.Fatal("collector dropped the first verified owner")
	}
	for i := 1; i < maxStreamFrameOwners; i++ {
		// The selected stream does not change on these appends, so Add reports false; the owner
		// slot is still recorded.
		c.Add(collectorOwner(video, "f"+strconv.Itoa(i), "", frameOrigin, false))
	}
	if got := len(c.owners[0]); got != maxStreamFrameOwners {
		t.Fatalf("owner slots = %d, want the cap %d", got, maxStreamFrameOwners)
	}

	untagged := SniffedStream{
		URL:             video,
		Format:          "hls",
		Kind:            StreamPrimary,
		Referer:         "http://192.168.1.10/",
		pageOrigin:      "http://192.168.1.10",
		unverifiedFrame: true,
	}
	if c.Add(untagged) {
		t.Error("untagged observation changed the selected stream")
	}
	stored := c.List()
	if len(stored) != 1 {
		t.Fatalf("collector holds %d streams, want 1", len(stored))
	}
	if stored[0].AudioURL != lanAudio {
		t.Errorf("companion audio = %q, want the verified owner's %q", stored[0].AudioURL, lanAudio)
	}
	if stored[0].frameOrigin != frameOrigin || stored[0].unverifiedFrame {
		t.Fatalf("untagged observation replaced the verified provenance: %+v", stored[0])
	}
	if referer, audio := stored[0].PlaybackContext(); referer != frameOrigin+"/" || audio != lanAudio {
		t.Errorf("PlaybackContext = %q, %q, want the verified iframe context", referer, audio)
	}
	if len(c.owners[0]) != maxStreamFrameOwners || c.owners[0][0].frame != "f0" {
		t.Fatalf("untagged observation evicted a verified owner slot: %d owners, first %q",
			len(c.owners[0]), c.owners[0][0].frame)
	}
}

// TestWave4LaneO1DCapPrefersUnverifiedOwner puts an unverified owner at the cap after verified
// ones and checks that a tagged capture from a new frame route reuses that slot instead of
// evicting the verified, selected owner. The LAN companion audio must survive the insertion.
func TestWave4LaneO1DCapPrefersUnverifiedOwner(t *testing.T) {
	const video = "https://cdn.example/video.m3u8"
	const lanAudio = "http://192.168.1.30/audio.m4s"
	const frameOrigin = "http://192.168.1.20"

	c := NewStreamCollector()
	if !c.Add(collectorOwner(video, "f0", lanAudio, frameOrigin, false)) {
		t.Fatal("collector dropped the first verified owner")
	}
	for i := 1; i < maxStreamFrameOwners-1; i++ {
		c.Add(collectorOwner(video, "f"+strconv.Itoa(i), "", frameOrigin, false))
	}
	c.Add(collectorOwner(video, "u1", "", "", true))
	if got := len(c.owners[0]); got != maxStreamFrameOwners {
		t.Fatalf("owner slots = %d, want the cap %d", got, maxStreamFrameOwners)
	}

	// A backed-off capture from a new frame route is weaker than the selected primary, so it can
	// only take an owner slot, never the stream's ownership.
	newOwner := collectorOwner(video, "fnew", "", frameOrigin, false)
	newOwner.Kind, newOwner.Format = StreamBackup, ""
	c.Add(newOwner)

	stored := c.List()
	if len(stored) != 1 {
		t.Fatalf("collector holds %d streams, want 1", len(stored))
	}
	if stored[0].AudioURL != lanAudio {
		t.Errorf("companion audio = %q, want the verified owner's %q", stored[0].AudioURL, lanAudio)
	}
	if stored[0].frameOrigin != frameOrigin || stored[0].unverifiedFrame {
		t.Fatalf("cap insertion changed the verified provenance: %+v", stored[0])
	}
	if len(c.owners[0]) != maxStreamFrameOwners || c.owners[0][0].frame != "f0" {
		t.Fatalf("cap insertion evicted the verified selected owner: %d owners, first %q",
			len(c.owners[0]), c.owners[0][0].frame)
	}
	var hasNew, hasUnverified bool
	for _, owner := range c.owners[0] {
		switch owner.frame {
		case "fnew":
			hasNew = true
		case "u1":
			hasUnverified = true
		}
	}
	if !hasNew || hasUnverified {
		t.Errorf("owner slots after insertion: new=%t unverified-still-present=%t, want the unverified slot reused", hasNew, hasUnverified)
	}
}

// TestWave4LaneO1DTopMarkupHintCannotDisplaceConfirmedIframe covers the media.hint precedence:
// a confirmed verified iframe capture with LAN companion audio is followed by a top-frame markup
// hint for the same URL that carries no companion. The hint must not promote itself, must not
// clear the companion, and must leave the iframe's provenance selected. A genuine confirmed
// top-frame capture for the same URL still promotes and clears the iframe's context.
func TestWave4LaneO1DTopMarkupHintCannotDisplaceConfirmedIframe(t *testing.T) {
	const page = "http://192.168.1.10/ui"
	const video = "https://cdn.example/video.m3u8"
	const lanAudio = "http://192.168.1.30/audio.m4s"
	confirmedPayload := `[{"url":"` + video + `","mime":"application/vnd.apple.mpegurl","audioURL":"` + lanAudio + `","frame":"f1","epoch":1,"href":"http://192.168.1.20/player"},` +
		`{"__kankanPage":{"href":"http://192.168.1.10/ui","epoch":1,"document":"doc"},"__kankanFrameOrigins":{"f1":"http://192.168.1.20"}}]`
	hintPayload := `[{"url":"` + video + `","mime":"application/vnd.apple.mpegurl","source":"media.hint","top":true,"epoch":1},` +
		`{"__kankanPage":{"href":"http://192.168.1.10/ui","epoch":1,"document":"doc"}}]`
	topPayload := `[{"url":"` + video + `","mime":"application/vnd.apple.mpegurl","audioURL":"` + lanAudio + `","top":true,"epoch":1},` +
		`{"__kankanPage":{"href":"http://192.168.1.10/ui","epoch":1,"document":"doc"}}]`

	confirmed := ParseSniffedJSON(confirmedPayload, page, "", "")
	if len(confirmed) != 1 || confirmed[0].frameOrigin != "http://192.168.1.20" || confirmed[0].AudioURL != lanAudio {
		t.Fatalf("confirmed iframe capture = %+v, want its verified scope and companion", confirmed)
	}
	hint := ParseSniffedJSON(hintPayload, page, "", "")
	if len(hint) != 1 || !hint[0].topFrame || !hint[0].hint || hint[0].AudioURL != "" {
		t.Fatalf("top-frame markup hint = %+v, want a hint without companion audio", hint)
	}

	c := NewStreamCollector()
	if !c.Add(confirmed[0]) {
		t.Fatal("collector dropped the confirmed iframe capture")
	}
	if c.Add(hint[0]) {
		t.Error("top-frame markup hint displaced the confirmed iframe capture")
	}
	stored := c.List()
	if len(stored) != 1 {
		t.Fatalf("collector holds %d streams, want 1", len(stored))
	}
	if stored[0].topFrame || stored[0].hint {
		t.Fatalf("markup hint took ownership: %+v", stored[0])
	}
	if stored[0].frameOrigin != "http://192.168.1.20" || stored[0].AudioURL != lanAudio {
		t.Fatalf("markup hint cleared the confirmed context: %+v", stored[0])
	}
	if referer, audio := stored[0].PlaybackContext(); referer != "http://192.168.1.20/" || audio != lanAudio {
		t.Errorf("PlaybackContext = %q, %q, want the confirmed iframe context", referer, audio)
	}

	// A genuine capture the top document itself made still takes ownership.
	top := ParseSniffedJSON(topPayload, page, "", "")
	if len(top) != 1 || !top[0].topFrame || top[0].hint {
		t.Fatalf("confirmed top-frame capture = %+v, want an explicit non-hint top classification", top)
	}
	if !c.Add(top[0]) {
		t.Fatal("collector did not promote a genuine top-frame capture")
	}
	promoted := c.List()
	if len(promoted) != 1 || !promoted[0].topFrame || promoted[0].frameOrigin != "http://192.168.1.10" {
		t.Fatalf("top-frame promotion = %+v, want the page's own scope", promoted)
	}
	if referer, audio := promoted[0].PlaybackContext(); referer != "http://192.168.1.10/" || audio != lanAudio {
		t.Errorf("promoted PlaybackContext = %q, %q, want the page Referer and LAN companion", referer, audio)
	}
}
