package browser

import "testing"

// Wave-4 Lane O1: the sniffer's SSRF guard used to check only the top page. A cross-origin
// public iframe embedded in a local, LAN or loopback page could therefore relay loopback,
// cloud-metadata or router URLs, and an opaque (sandboxed, event.origin "null") or
// origin-shed iframe inherited the page Referer — and with it the page's local reach — for
// both its primary stream and its companion audio track. Every capture must now pass the
// requesting frame's own verified origin as well, while public frames keep collecting
// public streams.

const laneO1PageRecord = `{"__kankanPage":{"href":"http://127.0.0.1:8080/ui","epoch":0,"document":"doc"},"__kankanFrameOrigins":{"f1":"https://evil.example"}}`

// TestWave4LaneO1CrossOriginIframeCannotReachLocalTargets pins the primary hole: a verified
// public iframe on a loopback page may keep collecting public CDN streams, but it must never
// steer playback at the viewer's own machine, the LAN, or a cloud metadata endpoint.
func TestWave4LaneO1CrossOriginIframeCannotReachLocalTargets(t *testing.T) {
	const page = "http://127.0.0.1:8080/ui"
	for _, target := range []string{
		"http://127.0.0.1:9222/secret.m3u8",
		"http://169.254.169.254/latest/meta-data/live.m3u8",
		"http://192.168.1.50/cam.m3u8",
	} {
		payload := `[{"url":"` + target + `","mime":"application/vnd.apple.mpegurl","frame":"f1","href":"https://evil.example/embed"},` +
			laneO1PageRecord + `]`
		if streams := ParseSniffedJSON(payload, page, "", ""); len(streams) != 0 {
			t.Errorf("public iframe relayed local target %q: %+v", target, streams)
		}
	}

	public := `[{"url":"https://cdn.example/live.m3u8","mime":"application/vnd.apple.mpegurl","frame":"f1","href":"https://evil.example/embed"},` +
		laneO1PageRecord + `]`
	streams := ParseSniffedJSON(public, page, "", "")
	if len(streams) != 1 || streams[0].URL != "https://cdn.example/live.m3u8" {
		t.Fatalf("public stream from a verified public iframe = %+v, want the CDN stream", streams)
	}
	if streams[0].frameOrigin != "https://evil.example" {
		t.Errorf("frame scope = %q, want the browser-verified iframe origin", streams[0].frameOrigin)
	}
	if streams[0].Referer != "https://evil.example/" {
		t.Errorf("verified iframe Referer = %q, want its own origin, not the loopback page", streams[0].Referer)
	}

	// A verified public iframe's companion audio must also pass the frame's own reach.
	withAudio := `[{"url":"https://cdn.example/live.m3u8","mime":"application/vnd.apple.mpegurl","audioURL":"http://127.0.0.1:9222/a.m4s","frame":"f1","href":"https://evil.example/embed"},` +
		laneO1PageRecord + `]`
	streams = ParseSniffedJSON(withAudio, page, "", "")
	if len(streams) != 1 || streams[0].AudioURL != "" {
		t.Fatalf("public iframe kept a loopback companion track: %+v", streams)
	}
}

// TestWave4LaneO1StreamsPathEnforcesFrameScope pins the same invariant on the per-frame
// Streams path the browser window actually drains with.
func TestWave4LaneO1StreamsPathEnforcesFrameScope(t *testing.T) {
	const page = "http://127.0.0.1:8080/ui"
	drain := ParseSnifferDrain(`[
		{"url":"http://127.0.0.1:9222/live.m3u8","mime":"application/vnd.apple.mpegurl","frame":"f1","epoch":1,"href":"https://evil.example/embed"},
		{"url":"https://cdn.example/live.m3u8","mime":"application/vnd.apple.mpegurl","frame":"",
		 "top":true,"epoch":0}
	]`)
	if streams := drain.Streams(page, "", ""); len(streams) != 1 || streams[0].URL != "https://cdn.example/live.m3u8" {
		t.Fatalf("Streams = %+v, want only the public top-frame stream", streams)
	}
	drain = ParseSnifferDrain(`[
		{"url":"http://127.0.0.1:9222/live.m3u8","mime":"application/vnd.apple.mpegurl","top":true,"epoch":0}
	]`)
	streams := drain.Streams(page, "", "")
	if len(streams) != 1 || streams[0].URL != "http://127.0.0.1:9222/live.m3u8" {
		t.Fatalf("Streams dropped a top-frame loopback capture: %+v", streams)
	}
}

// TestWave4LaneO1OpaqueIframeCannotInheritPageReach pins the fallback hole: a frame with no
// browser-reported origin (sandboxed "null", origin shed by trimFrames, or an untagged
// non-top capture) must not borrow the loopback page's Referer for local streams or for its
// companion audio track. Public streams remain collectible without a frame origin.
func TestWave4LaneO1OpaqueIframeCannotInheritPageReach(t *testing.T) {
	const page = "http://127.0.0.1:8080/ui"
	const pageRecord = `{"__kankanPage":{"href":"http://127.0.0.1:8080/ui","epoch":0,"document":"doc"}}`
	localAudio := "http://127.0.0.1:9222/a.m4s"

	for _, tc := range []struct {
		name string
		item string
	}{
		{
			"unverified frame",
			`{"url":"http://127.0.0.1:9222/live.m3u8","mime":"application/vnd.apple.mpegurl","audioURL":"` + localAudio + `","frame":"f2","href":"https://evil.example/embed"}`,
		},
		{
			"untagged non-top frame",
			`{"url":"http://127.0.0.1:9222/live.m3u8","mime":"application/vnd.apple.mpegurl","audioURL":"` + localAudio + `","href":"https://evil.example/embed"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := `[` + tc.item + `,` + pageRecord + `]`
			if streams := ParseSniffedJSON(payload, page, "", ""); len(streams) != 0 {
				t.Fatalf("opaque frame kept local stream %+v", streams)
			}
		})
	}

	// The primary URL is public, so the capture is kept, but the loopback companion track is
	// stripped and stays stripped through the collector and PlaybackContext.
	for _, tc := range []struct {
		name string
		item string
	}{
		{
			"unverified frame",
			`{"url":"https://cdn.example/live.m3u8","mime":"application/vnd.apple.mpegurl","audioURL":"` + localAudio + `","frame":"f2","href":"https://evil.example/embed"}`,
		},
		{
			"untagged non-top frame",
			`{"url":"https://cdn.example/live.m3u8","mime":"application/vnd.apple.mpegurl","audioURL":"` + localAudio + `","href":"https://evil.example/embed"}`,
		},
	} {
		t.Run(tc.name+"/public stream", func(t *testing.T) {
			payload := `[` + tc.item + `,` + pageRecord + `]`
			streams := ParseSniffedJSON(payload, page, "", "")
			if len(streams) != 1 || streams[0].URL != "https://cdn.example/live.m3u8" {
				t.Fatalf("public stream from an opaque frame = %+v, want one stream", streams)
			}
			if streams[0].AudioURL != "" {
				t.Errorf("opaque frame kept loopback audio %q", streams[0].AudioURL)
			}
			if streams[0].frameOrigin != "" {
				t.Errorf("opaque frame stored a frame scope %q, want empty", streams[0].frameOrigin)
			}
			c := NewStreamCollector()
			if !c.Add(streams[0]) {
				t.Fatal("collector dropped the public stream")
			}
			stored := c.List()
			if len(stored) != 1 || stored[0].AudioURL != "" {
				t.Fatalf("collector stored companion audio %+v", stored)
			}
			if _, audio := stored[0].PlaybackContext(); audio != "" {
				t.Errorf("PlaybackContext resurrected loopback audio %q", audio)
			}
		})
	}
}

// TestWave4LaneO1VerifiedLANIframeKeepsLANReachOnly proves the frame tier is enforced with
// the same locality rule as the page: a LAN iframe on a LAN page keeps LAN streams, but gains
// nothing over loopback or the metadata endpoint.
func TestWave4LaneO1VerifiedLANIframeKeepsLANReachOnly(t *testing.T) {
	const page = "http://192.168.1.10/ui"
	const pageRecord = `{"__kankanPage":{"href":"http://192.168.1.10/ui","epoch":0,"document":"doc"},"__kankanFrameOrigins":{"f3":"http://192.168.1.20"}}`
	payload := func(target string) string {
		return `[{"url":"` + target + `","mime":"application/vnd.apple.mpegurl","frame":"f3","href":"http://192.168.1.20/player"},` +
			pageRecord + `]`
	}
	for _, target := range []string{
		"http://127.0.0.1:9222/live.m3u8",
		"http://169.254.169.254/meta.m3u8",
	} {
		if streams := ParseSniffedJSON(payload(target), page, "", ""); len(streams) != 0 {
			t.Errorf("LAN iframe relayed more-local target %q: %+v", target, streams)
		}
	}
	streams := ParseSniffedJSON(payload("http://192.168.1.30/live.m3u8"), page, "", "")
	if len(streams) != 1 || streams[0].URL != "http://192.168.1.30/live.m3u8" {
		t.Fatalf("LAN iframe LAN stream = %+v, want one stream", streams)
	}
	if streams[0].frameOrigin != "http://192.168.1.20" {
		t.Errorf("frame scope = %q, want the LAN iframe origin", streams[0].frameOrigin)
	}
	if streams[0].Referer != "http://192.168.1.20/" {
		t.Errorf("LAN iframe Referer = %q, want its own origin", streams[0].Referer)
	}
}

// TestWave4LaneO1PlaybackContextNeverPromotesOpaqueFrame pins the stored context: a stream
// whose only frame evidence was the promoted page Referer must not be replayed, and an opaque
// frame's companion audio is stripped even when the primary URL is public. A genuine top-frame
// capture on the same loopback page still plays with its Referer and audio intact.
func TestWave4LaneO1PlaybackContextNeverPromotesOpaqueFrame(t *testing.T) {
	const localAudio = "http://127.0.0.1:9222/a.m4s"
	for _, tc := range []struct {
		name   string
		stream SniffedStream
	}{
		{
			"opaque subframe on loopback page",
			SniffedStream{URL: "http://127.0.0.1:9222/live.m3u8", Referer: "http://127.0.0.1:8080/ui", AudioURL: localAudio,
				pageOrigin: "http://127.0.0.1:8080", unverifiedFrame: true},
		},
		{
			"verified public subframe on loopback page",
			SniffedStream{URL: "http://127.0.0.1:9222/live.m3u8", Referer: "https://evil.example/", AudioURL: localAudio,
				pageOrigin: "http://127.0.0.1:8080", frameOrigin: "https://evil.example"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if referer, audio := tc.stream.PlaybackContext(); referer != "" || audio != "" {
				t.Fatalf("PlaybackContext = %q, %q, want fail-closed", referer, audio)
			}
		})
	}

	// A stream a Go caller builds directly has no unverifiedFrame mark, so its caller-supplied
	// Referer stands in for the frame scope instead of being discarded (Lane O1B finding 3).
	direct := SniffedStream{URL: "http://127.0.0.1:9222/live.m3u8", Referer: "http://127.0.0.1:8080/ui", AudioURL: localAudio}
	if referer, audio := direct.PlaybackContext(); audio != localAudio || referer != "http://127.0.0.1:8080/" {
		t.Errorf("direct construction context = %q, %q, want the loopback Referer and audio", referer, audio)
	}

	opaque := SniffedStream{URL: "https://cdn.example/live.m3u8", Referer: "http://127.0.0.1:8080/ui",
		AudioURL: localAudio, pageOrigin: "http://127.0.0.1:8080", unverifiedFrame: true}
	if _, audio := opaque.PlaybackContext(); audio != "" {
		t.Errorf("opaque frame kept loopback companion audio %q", audio)
	}

	verifiedPublic := SniffedStream{URL: "https://cdn.example/live.m3u8", Referer: "https://evil.example/",
		AudioURL: localAudio, pageOrigin: "http://127.0.0.1:8080", frameOrigin: "https://evil.example"}
	if referer, audio := verifiedPublic.PlaybackContext(); audio != "" || referer != "https://evil.example/" {
		t.Errorf("verified public frame context = %q, %q, want its own Referer without local audio", referer, audio)
	}

	top := SniffedStream{URL: "http://127.0.0.1:9222/live.m3u8", Referer: "http://127.0.0.1:8080/ui",
		AudioURL: localAudio, pageOrigin: "http://127.0.0.1:8080", frameOrigin: "http://127.0.0.1:8080"}
	// The stream and its audio live on port 9222, so the stored Referer is the page origin.
	if referer, audio := top.PlaybackContext(); audio != localAudio || referer != "http://127.0.0.1:8080/" {
		t.Errorf("top-frame loopback context = %q, %q, want the page Referer and local audio", referer, audio)
	}
}

// TestWave4LaneO1TopFrameLocalPageStillPlays is the non-regression control: a user-opened
// loopback page keeps its own loopback stream and companion audio end to end.
func TestWave4LaneO1TopFrameLocalPageStillPlays(t *testing.T) {
	const page = "http://127.0.0.1:8080/ui"
	const localAudio = "http://127.0.0.1:9222/a.m4s"
	payload := `[{"url":"http://127.0.0.1:9222/live.m3u8","mime":"application/vnd.apple.mpegurl","audioURL":"` + localAudio + `","top":true}]`
	streams := ParseSniffedJSON(payload, page, "", "")
	if len(streams) != 1 || streams[0].AudioURL != localAudio {
		t.Fatalf("top-frame loopback capture = %+v, want the stream with its audio", streams)
	}
	c := NewStreamCollector()
	if !c.Add(streams[0]) {
		t.Fatal("collector dropped the top-frame loopback stream")
	}
	referer, audio := c.List()[0].PlaybackContext()
	if audio != localAudio {
		t.Errorf("PlaybackContext audio = %q, want %q", audio, localAudio)
	}
	// The stream lives on port 9222, so the page Referer is reduced to its origin.
	if referer != "http://127.0.0.1:8080/" {
		t.Errorf("PlaybackContext referer = %q, want the page origin", referer)
	}
}
