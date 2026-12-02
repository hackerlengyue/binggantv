package browser

import "testing"

// Wave-4 Lane O1B: review follow-ups for the sniffer's frame-scope guard.
//
//  1. Conflicting frame metadata (top:true together with a frame ID) must never inherit the top
//     page's scope; the preload never emits such an item, so streams() drops it outright.
//  2. A later verified capture of the same frame route used to copy only its audio onto the
//     earlier unverified entry, which PlaybackContext then stripped again. Provenance and audio
//     are now adopted together, and an unverified capture can never downgrade a verified entry.
//  3. A SniffedStream constructed directly in Go keeps its caller-supplied Referer as its frame
//     context; only captures streams() emitted without a frame origin are marked unverified.

func TestWave4LaneO1BContradictoryTopFrameCaptureDropped(t *testing.T) {
	const loopPage = "http://127.0.0.1:8080/ui"
	const loopRecord = `{"__kankanPage":{"href":"http://127.0.0.1:8080/ui","epoch":1,"document":"doc"},"__kankanFrameOrigins":{"f1":"https://evil.example"}}`
	const lanPage = "http://192.168.1.10/ui"
	const lanRecord = `{"__kankanPage":{"href":"http://192.168.1.10/ui","epoch":1,"document":"doc"},"__kankanFrameOrigins":{"f1":"https://evil.example"}}`
	// Each target is one the top page could reach on its own but the verified frame cannot, so
	// the old frameScope=page behavior would have kept every one of these captures.
	for _, tc := range []struct {
		name   string
		page   string
		item   string
		record string
	}{
		{
			"public frame claiming top on a loopback page",
			loopPage,
			`{"url":"http://127.0.0.1:9222/live.m3u8","mime":"application/vnd.apple.mpegurl","audioURL":"http://127.0.0.1:9222/a.m4s","top":true,"frame":"f1","epoch":1,"href":"https://evil.example/embed"}`,
			loopRecord,
		},
		{
			"public frame claiming top on a LAN page",
			lanPage,
			`{"url":"http://192.168.1.30/live.m3u8","mime":"application/vnd.apple.mpegurl","top":true,"frame":"f1","epoch":1,"href":"https://evil.example/embed"}`,
			lanRecord,
		},
		{
			"unverified frame claiming top on a loopback page",
			loopPage,
			`{"url":"http://127.0.0.1:9222/live.m3u8","mime":"application/vnd.apple.mpegurl","top":true,"frame":"f2","epoch":1}`,
			loopRecord,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := `[` + tc.item + `,` + tc.record + `]`
			if streams := ParseSniffedJSON(payload, tc.page, "", ""); len(streams) != 0 {
				t.Fatalf("contradictory top/frame capture kept as %+v, want dropped", streams)
			}
		})
	}

	// The contradiction guard does not narrow the genuine cases: a top-frame capture on the
	// loopback page keeps its own local stream and audio, and verified iframes keep collecting
	// exactly what their browser-reported origin can reach.
	top := ParseSniffedJSON(`[{"url":"http://127.0.0.1:9222/live.m3u8","mime":"application/vnd.apple.mpegurl","audioURL":"http://127.0.0.1:9222/a.m4s","top":true,"epoch":1}]`, loopPage, "", "")
	if len(top) != 1 || top[0].AudioURL == "" || top[0].unverifiedFrame {
		t.Fatalf("top-frame loopback capture = %+v, want the stream with its audio", top)
	}
	verified := ParseSniffedJSON(`[{"url":"https://cdn.example/live.m3u8","mime":"application/vnd.apple.mpegurl","frame":"f1","epoch":1,"href":"https://evil.example/embed"},`+loopRecord+`]`, loopPage, "", "")
	if len(verified) != 1 || verified[0].frameOrigin != "https://evil.example" || verified[0].unverifiedFrame {
		t.Fatalf("verified public iframe capture = %+v, want its verified scope", verified)
	}
	lanRecordLAN := `{"__kankanPage":{"href":"http://192.168.1.10/ui","epoch":1,"document":"doc"},"__kankanFrameOrigins":{"f1":"http://192.168.1.20"}}`
	verifiedLAN := ParseSniffedJSON(`[{"url":"http://192.168.1.30/live.m3u8","mime":"application/vnd.apple.mpegurl","frame":"f1","epoch":1,"href":"http://192.168.1.20/player"},`+lanRecordLAN+`]`, lanPage, "", "")
	if len(verifiedLAN) != 1 || verifiedLAN[0].frameOrigin != "http://192.168.1.20" || verifiedLAN[0].unverifiedFrame {
		t.Fatalf("verified LAN iframe capture = %+v, want its verified scope", verifiedLAN)
	}
}

// TestWave4LaneO1BItemContextNeverVouchesContradictoryFrame guards itemContext itself: even if a
// contradictory item reached it, its href claim is rejected instead of being judged by the page.
func TestWave4LaneO1BItemContextNeverVouchesContradictoryFrame(t *testing.T) {
	const page = "https://video.example/watch"
	drain := ParseSnifferDrain(`[{"__kankanPage":{"href":"https://video.example/watch","epoch":0,"document":"d"},"__kankanFrameOrigins":{"f1":"https://bank.example"}}]`)
	contradictory := sniffedItem{TopFrame: true, Frame: "f1", Href: "https://video.example/other-episode"}
	if drain.frameHrefVouched(contradictory, contradictory.Href, page) {
		t.Fatal("contradictory top/frame item vouched for the observed page address")
	}
	unverified := sniffedItem{TopFrame: true, Frame: "f2", Href: "https://video.example/other-episode"}
	if drain.frameHrefVouched(unverified, unverified.Href, page) {
		t.Fatal("unverified contradictory item vouched for the observed page address")
	}
}

// TestWave4LaneO1BVerifiedCaptureUpgradesUnverifiedAudio reproduces the review sequence: drain 1
// captures a public video from a LAN iframe before the browser reported its origin, so the LAN
// companion audio is stripped. Drain 2 for the same frame and epoch is verified and carries that
// audio; the collector must adopt provenance and audio together so playback keeps the companion.
func TestWave4LaneO1BVerifiedCaptureUpgradesUnverifiedAudio(t *testing.T) {
	const page = "http://192.168.1.10/ui"
	const video = "https://cdn.example/video.m3u8"
	const lanAudio = "http://192.168.1.30/audio.m4s"
	unverifiedPayload := `[{"url":"` + video + `","mime":"application/vnd.apple.mpegurl","audioURL":"` + lanAudio + `","frame":"f1","epoch":1,"href":"http://192.168.1.20/player"},` +
		`{"__kankanPage":{"href":"http://192.168.1.10/ui","epoch":1,"document":"doc"}}]`
	verifiedPayload := `[{"url":"` + video + `","mime":"application/vnd.apple.mpegurl","audioURL":"` + lanAudio + `","frame":"f1","epoch":1,"href":"http://192.168.1.20/player"},` +
		`{"__kankanPage":{"href":"http://192.168.1.10/ui","epoch":1,"document":"doc"},"__kankanFrameOrigins":{"f1":"http://192.168.1.20"}}]`

	first := ParseSniffedJSON(unverifiedPayload, page, "", "")
	if len(first) != 1 || first[0].AudioURL != "" || !first[0].unverifiedFrame || first[0].frameOrigin != "" {
		t.Fatalf("unverified LAN iframe capture = %+v, want the public video without its audio", first)
	}
	second := ParseSniffedJSON(verifiedPayload, page, "", "")
	if len(second) != 1 || second[0].AudioURL != lanAudio || second[0].frameOrigin != "http://192.168.1.20" || second[0].unverifiedFrame {
		t.Fatalf("verified LAN iframe capture = %+v, want its verified scope and audio", second)
	}

	c := NewStreamCollector()
	if !c.Add(first[0]) {
		t.Fatal("collector dropped the first capture")
	}
	if !c.Add(second[0]) {
		t.Fatal("collector did not merge the verified capture")
	}
	stored := c.List()
	if len(stored) != 1 {
		t.Fatalf("collector holds %d streams, want 1", len(stored))
	}
	if stored[0].AudioURL != lanAudio || stored[0].frameOrigin != "http://192.168.1.20" || stored[0].unverifiedFrame {
		t.Fatalf("merged capture = %+v, want the verified scope and audio adopted together", stored[0])
	}
	referer, audio := stored[0].PlaybackContext()
	if audio != lanAudio {
		t.Errorf("PlaybackContext audio = %q, want %q", audio, lanAudio)
	}
	if referer != "http://192.168.1.20/" {
		t.Errorf("PlaybackContext referer = %q, want the verified iframe origin", referer)
	}
}

// TestWave4LaneO1BUnverifiedCaptureCannotDowngradeVerifiedEntry is the reverse guard: once an
// entry carries the browser-reported scope, a later unverified capture of the same route may not
// replace that scope or its Referer, and may not attach its own companion track.
func TestWave4LaneO1BUnverifiedCaptureCannotDowngradeVerifiedEntry(t *testing.T) {
	const page = "http://192.168.1.10/ui"
	const video = "https://cdn.example/video.m3u8"
	const lanAudio = "http://192.168.1.30/audio.m4s"
	const publicAudio = "https://cdn.example/audio.m4s"
	verifiedPayload := `[{"url":"` + video + `","mime":"application/vnd.apple.mpegurl","audioURL":"` + lanAudio + `","frame":"f1","epoch":1,"href":"http://192.168.1.20/player"},` +
		`{"__kankanPage":{"href":"http://192.168.1.10/ui","epoch":1,"document":"doc"},"__kankanFrameOrigins":{"f1":"http://192.168.1.20"}}]`
	// The unverified capture names a public companion and falls back to the page Referer, so its
	// own parse keeps both; merging them onto the verified entry would silently widen what the
	// verified frame scope had authorized.
	unverifiedPayload := `[{"url":"` + video + `","mime":"application/vnd.apple.mpegurl","audioURL":"` + publicAudio + `","frame":"f1","epoch":1,"href":"http://192.168.1.20/player"},` +
		`{"__kankanPage":{"href":"http://192.168.1.10/ui","epoch":1,"document":"doc"}}]`

	verified := ParseSniffedJSON(verifiedPayload, page, "", "")
	unverified := ParseSniffedJSON(unverifiedPayload, page, "", "")
	if len(verified) != 1 || len(unverified) != 1 {
		t.Fatalf("captures = %+v / %+v, want one each", verified, unverified)
	}
	if !unverified[0].unverifiedFrame || unverified[0].AudioURL != publicAudio {
		t.Fatalf("unverified capture = %+v, want the fallback page context", unverified[0])
	}

	c := NewStreamCollector()
	if !c.Add(verified[0]) {
		t.Fatal("collector dropped the verified capture")
	}
	if c.Add(unverified[0]) {
		t.Error("collector changed on an unverified capture, want a no-op merge")
	}
	stored := c.List()
	if len(stored) != 1 {
		t.Fatalf("collector holds %d streams, want 1", len(stored))
	}
	if stored[0].frameOrigin != "http://192.168.1.20" || stored[0].unverifiedFrame {
		t.Fatalf("verified scope was downgraded: %+v", stored[0])
	}
	if stored[0].AudioURL != lanAudio {
		t.Errorf("companion audio = %q, want the verified capture's %q", stored[0].AudioURL, lanAudio)
	}
	if stored[0].Referer != "http://192.168.1.20/" {
		t.Errorf("Referer = %q, want the verified iframe origin", stored[0].Referer)
	}
}

// TestWave4LaneO1BPlaybackContextDirectConstruction covers every way PlaybackContext decides the
// frame scope: direct Go construction (no mark, Referer stands in), a public caller referencing a
// local target (fails closed), an explicitly unverified subframe, a verified public subframe, and
// a genuine top frame on a loopback page.
func TestWave4LaneO1BPlaybackContextDirectConstruction(t *testing.T) {
	const localVideo = "http://127.0.0.1:9222/live.m3u8"
	const localAudio = "http://127.0.0.1:9222/a.m4s"
	const localPage = "http://127.0.0.1:8080/ui"
	const loopbackPageOrigin = "http://127.0.0.1:8080"

	direct := SniffedStream{URL: localVideo, Referer: localPage, AudioURL: localAudio}
	if referer, audio := direct.PlaybackContext(); referer != "http://127.0.0.1:8080/" || audio != localAudio {
		t.Errorf("direct construction context = %q, %q, want the loopback Referer and audio", referer, audio)
	}

	forged := SniffedStream{URL: localVideo, Referer: "https://evil.example/page", AudioURL: localAudio}
	if referer, audio := forged.PlaybackContext(); referer != "" || audio != "" {
		t.Errorf("public referer reaching a local target = %q, %q, want fail-closed", referer, audio)
	}

	opaque := SniffedStream{URL: "https://cdn.example/live.m3u8", Referer: localPage, AudioURL: localAudio,
		pageOrigin: loopbackPageOrigin, unverifiedFrame: true}
	if referer, audio := opaque.PlaybackContext(); referer != "http://127.0.0.1:8080/" || audio != "" {
		t.Errorf("unverified subframe context = %q, %q, want the page Referer without local audio", referer, audio)
	}

	opaqueLocal := SniffedStream{URL: localVideo, Referer: localPage, AudioURL: localAudio,
		pageOrigin: loopbackPageOrigin, unverifiedFrame: true}
	if referer, audio := opaqueLocal.PlaybackContext(); referer != "" || audio != "" {
		t.Errorf("unverified subframe local stream = %q, %q, want fail-closed", referer, audio)
	}

	verifiedPublic := SniffedStream{URL: localVideo, Referer: "https://evil.example/", AudioURL: localAudio,
		pageOrigin: loopbackPageOrigin, frameOrigin: "https://evil.example"}
	if referer, audio := verifiedPublic.PlaybackContext(); referer != "" || audio != "" {
		t.Errorf("verified public subframe local stream = %q, %q, want fail-closed", referer, audio)
	}

	top := SniffedStream{URL: localVideo, Referer: localPage, AudioURL: localAudio,
		pageOrigin: loopbackPageOrigin, frameOrigin: loopbackPageOrigin}
	if referer, audio := top.PlaybackContext(); referer != "http://127.0.0.1:8080/" || audio != localAudio {
		t.Errorf("top-frame loopback context = %q, %q, want the page Referer and audio", referer, audio)
	}
}

// TestWave4LaneO1BStreamsMarksUnverifiedFrames pins the distinction PlaybackContext relies on:
// every capture streams() emits has either a verified frame origin or the unverified mark, while
// a top-frame capture carries the page's own origin.
func TestWave4LaneO1BStreamsMarksUnverifiedFrames(t *testing.T) {
	const page = "http://127.0.0.1:8080/ui"
	unverified := ParseSniffedJSON(`[{"url":"https://cdn.example/live.m3u8","frame":"f1"}]`, page, "", "")
	if len(unverified) != 1 || !unverified[0].unverifiedFrame || unverified[0].frameOrigin != "" {
		t.Fatalf("unverified frame capture = %+v, want the explicit mark and no origin", unverified)
	}
	verified := ParseSniffedJSON(`[
		{"url":"https://cdn.example/live.m3u8","frame":"f1"},
		{"__kankanPage":{"href":"http://127.0.0.1:8080/ui","epoch":0,"document":"d"},"__kankanFrameOrigins":{"f1":"https://embed.example"}}
	]`, page, "", "")
	if len(verified) != 1 || verified[0].unverifiedFrame || verified[0].frameOrigin != "https://embed.example" {
		t.Fatalf("verified frame capture = %+v, want its browser-reported origin", verified)
	}
	top := ParseSniffedJSON(`[{"url":"https://cdn.example/live.m3u8","top":true}]`, page, "", "")
	if len(top) != 1 || top[0].unverifiedFrame || top[0].frameOrigin != "http://127.0.0.1:8080" {
		t.Fatalf("top-frame capture = %+v, want the page origin and no unverified mark", top)
	}
}
