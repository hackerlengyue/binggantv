package browser

import (
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Round 67 security hardening (SecFix-08): the browser sniffer bridge is a page-facing surface.
// Everything below pins the four properties that keep an untrusted page from using it against the
// viewer: locked bridge globals, an origin-checked Referer, bounded return values, and a capture
// filter that refuses to point playback at the viewer's own machine or LAN.

// TestSecFix08SameOrigin pins the origin comparison every other guard leans on, including the
// scheme, host casing, scheme-default port and non-web address cases.
func TestSecFix08SameOrigin(t *testing.T) {
	same := [][2]string{
		{"https://page.example/watch", "https://page.example/other?x=1#y"},
		{"https://Page.Example:443/a", "https://page.example/b"},
		{"http://page.example:80/a", "http://page.example/b"},
		{"http://page.example:8080/a", "http://page.example:8080/b"},
	}
	for _, tc := range same {
		if !SameOrigin(tc[0], tc[1]) {
			t.Errorf("SameOrigin(%q, %q) = false, want true", tc[0], tc[1])
		}
	}
	different := [][2]string{
		{"https://page.example/a", "https://evil.example/a"},
		{"https://page.example/a", "http://page.example/a"},
		{"https://page.example:8443/a", "https://page.example/a"},
		{"https://page.example/a", "https://sub.page.example/a"},
		{"https://page.example/a", ""},
		{"", ""},
		{"javascript:alert(1)", "javascript:alert(1)"},
		{"about:blank", "about:blank"},
		{"https://page.example/a", "not a url"},
	}
	for _, tc := range different {
		if SameOrigin(tc[0], tc[1]) {
			t.Errorf("SameOrigin(%q, %q) = true, want false", tc[0], tc[1])
		}
	}
}

// TestSecFix08RefererCannotBeForgedCrossOrigin reproduces the P0: a top-frame capture carries a
// page-controlled "href", so a page script could label its own stream with another site's Referer
// and inherit that site's cookies on playback. The claim must collapse to the page Go observed.
func TestSecFix08RefererCannotBeForgedCrossOrigin(t *testing.T) {
	const page = "https://video.example/watch"
	streams := ParseSniffedJSON(`[
		{"url":"https://cdn.example/live.m3u8","mime":"application/vnd.apple.mpegurl","href":"https://bank.example/account","top":true},
		{"url":"https://video.example/third.m3u8","mime":"application/vnd.apple.mpegurl","href":"https://video.example/other-episode","top":true}
	]`, page, "", "")
	if len(streams) != 2 {
		t.Fatalf("parsed %d streams, want 2: %+v", len(streams), streams)
	}
	if got := streams[0].Referer; got != "https://video.example/" {
		t.Errorf("forged top-frame href gave Referer %q, want the observed page %q", got, page)
	}
	if got := streams[1].Referer; got != "https://video.example/other-episode" {
		t.Errorf("same-origin SPA href Referer = %q, want the page's own route", got)
	}

	// The forged claim must not move the relative-URL base either.
	relative := ParseSniffedJSON(`[{"url":"seg/a.m3u8","top":true,"href":"https://bank.example/dir/page"}]`, page, "", "")
	if len(relative) != 1 || relative[0].URL != "https://video.example/seg/a.m3u8" {
		t.Fatalf("relative URL resolved against a forged top-frame href: %+v", relative)
	}

}

func TestSecFix08UnverifiedFrameFallsBackToPage(t *testing.T) {
	const page = "https://video.example/watch"
	for _, tc := range []struct {
		name    string
		payload string
	}{
		{"no frame", `[{"url":"seg/a.m3u8","href":"https://bank.example/dir/page"}]`},
		{"unknown frame", `[{"url":"seg/a.m3u8","frame":"unknown","href":"https://bank.example/dir/page"}]`},
		{"origin with path", `[
			{"url":"seg/a.m3u8","frame":"f1","href":"https://bank.example/dir/page"},
			{"__kankanPage":{"href":"https://video.example/watch"},"__kankanFrameOrigins":{"f1":"https://bank.example/path"}}
		]`},
		{"superseded frame origins", `[
			{"url":"seg/a.m3u8","frame":"f1","href":"https://bank.example/dir/page"},
			{"__kankanPage":{"href":"https://video.example/watch"},"__kankanFrameOrigins":{"f1":"https://bank.example"}},
			{"__kankanPage":{"href":"https://video.example/watch"}}
		]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			streams := ParseSniffedJSON(tc.payload, page, "", "")
			if len(streams) != 1 || streams[0].Referer != page || streams[0].URL != "https://video.example/seg/a.m3u8" {
				t.Fatalf("unverified frame resolved as %+v, want the observed page context", streams)
			}
		})
	}

	// Contradictory metadata is dropped outright: the preload never tags a capture both
	// top-frame and inside an iframe, so such an item can never inherit the page's scope.
	contradictory := ParseSniffedJSON(`[
		{"url":"seg/a.m3u8","top":true,"frame":"f1","href":"https://bank.example/dir/page"},
		{"__kankanPage":{"href":"https://video.example/watch"},"__kankanFrameOrigins":{"f1":"https://bank.example"}}
	]`, page, "", "")
	if len(contradictory) != 0 {
		t.Fatalf("contradictory top/frame capture kept as %+v, want dropped", contradictory)
	}
}

// TestSecFix08VerifiedIframeRefererStillWorks proves the guard does not break the case it exists
// for: an iframe legitimately serving the stream keeps its own Referer, because the browser
// reported that origin for its postMessage.
func TestSecFix08VerifiedIframeRefererStillWorks(t *testing.T) {
	const page = "https://video.example/watch"
	const frame = "https://embed.example/player"
	payload := `[
		{"url":"https://embed.example/frame.m3u8","mime":"application/vnd.apple.mpegurl","frame":"f1","href":"https://embed.example/player"},
		{"url":"https://cdn.example/spoof.m3u8","mime":"application/vnd.apple.mpegurl","frame":"f1","href":"https://bank.example/account"},
		{"__kankanPage":{"href":"https://video.example/watch","epoch":0,"document":"doc"},
		 "__kankanFrameOrigins":{"f1":"https://embed.example"}}
	]`
	streams := ParseSniffedJSON(payload, page, "", "")
	if len(streams) != 2 {
		t.Fatalf("parsed %d streams, want 2: %+v", len(streams), streams)
	}
	if got := streams[0].Referer; got != frame {
		t.Errorf("verified iframe Referer = %q, want %q", got, frame)
	}
	if got := streams[1].Referer; got != "https://video.example/" {
		t.Errorf("cross-origin iframe claim Referer = %q, want the observed page %q", got, page)
	}

	// A frame origin that is not a plain web origin is dropped rather than trusted.
	bad := ParseSnifferDrain(`[{"__kankanPage":{"href":"https://video.example/watch","epoch":0,"document":"d"},
		"__kankanFrameOrigins":{"f1":"null","f2":"not an origin","f3":"https://embed.example"}}]`)
	if len(bad.VerifiedFrameOrigins) != 1 || bad.VerifiedFrameOrigins["f3"] != "https://embed.example" {
		t.Fatalf("frame origins = %+v, want only the plain https origin", bad.VerifiedFrameOrigins)
	}
}

// TestSecFix08PublicPageCannotReachLocalTargets reproduces the P2: an untrusted public page that
// names a loopback, metadata or router URL must not be able to talk the user into playing it.
func TestSecFix08PublicPageCannotReachLocalTargets(t *testing.T) {
	const page = "https://video.example/watch"
	dropped := []string{
		"http://127.0.0.1:8080/secret.m3u8",
		"http://127.9.9.9/live.m3u8",
		"http://[::1]/live.m3u8",
		"http://[::ffff:127.0.0.1]/live.m3u8",
		"http://[::ffff:169.254.169.254]/live.m3u8",
		"http://[::ffff:192.168.1.1]/live.m3u8",
		"http://127.1/live.m3u8",
		"http://2130706433/live.m3u8",
		"http://0177.0.0.1/live.m3u8",
		"http://0x7f.1/live.m3u8",
		"http://127。0。0。1/live.m3u8",
		"http://localhost:8080/live.m3u8",
		"http://localhost./live.m3u8",
		"http://child.localhost./live.m3u8",
		"http://child。localhost。/live.m3u8",
		"http://[::]/live.m3u8",
		"http://0.0.0.0/live.m3u8",
		"http://169.254.169.254/meta.m3u8",
		"http://[fe80::1]/live.m3u8",
		"http://192.168.1.1/cam.m3u8",
		"http://10.0.0.5/live.m3u8",
		"http://172.16.3.4/live.m3u8",
		"http://100.64.0.1/live.m3u8",
		"http://100.127.255.254/live.m3u8",
		"http://[fc00::1]/live.m3u8",
		"http://[fd00::1]/live.m3u8",
		"http://239.0.0.1/live.m3u8",
	}
	for _, target := range dropped {
		if SniffTargetAllowed(page, target) {
			t.Errorf("public page capture of %q was allowed", target)
		}
		streams := ParseSniffedJSON(`[{"url":"`+target+`","mime":"application/vnd.apple.mpegurl"}]`, page, "", "")
		if len(streams) != 0 {
			t.Errorf("public page kept local stream %q: %+v", target, streams)
		}
	}

	// A public CDN URL is still collected from a public page.
	if !SniffTargetAllowed(page, "https://cdn.example/live.m3u8") {
		t.Error("public page capture of a public CDN URL was blocked")
	}
	// So is a LAN page keeping its own LAN stream (LAN IPTV), a loopback page keeping a
	// loopback stream, and a public page reaching a host on the same LAN as the page.
	allowed := [][2]string{
		{"http://192.168.1.10/", "http://192.168.1.10/live.m3u8"},
		{"http://192.168.1.10/", "http://192.168.1.99:8080/other.m3u8"},
		{"http://127.0.0.1:9090/ui/", "http://127.0.0.1:8080/live.m3u8"},
		{"http://localhost:9090/", "http://127.0.0.1:8080/live.m3u8"},
		{"http://169.254.1.5/", "http://169.254.169.254/meta.m3u8"},
		{page, "http://100.128.0.1/live.m3u8"},
		{page, "http://0x08080808/live.m3u8"},
	}
	for _, tc := range allowed {
		if !SniffTargetAllowed(tc[0], tc[1]) {
			t.Errorf("local page %q capture of %q was blocked", tc[0], tc[1])
		}
	}

	// A page with no usable address never reaches a local target.
	if SniffTargetAllowed("", "http://127.0.0.1/live.m3u8") {
		t.Error("an addressless page reached a loopback target")
	}
}

// TestSecFix08TransitionAddressesAndMetadataNamesStayClosed pins RedTeam-03 P1: an IPv6
// transition address reaches an IPv4 host, so classifying the ::/96 or 2002::/16 wrapper as
// public let a public page point playback at loopback, the LAN or a cloud metadata endpoint
// through it. The metadata hostnames are the same endpoint spelled as a name.
func TestSecFix08TransitionAddressesAndMetadataNamesStayClosed(t *testing.T) {
	const page = "https://video.example/watch"
	for _, target := range []string{
		"http://[64:ff9b::a9fe:a9fe]/meta.m3u8", // NAT64 of 169.254.169.254
		"http://[64:ff9b::7f00:1]/loop.m3u8",    // NAT64 of 127.0.0.1
		"http://[64:ff9b::c0a8:101]/lan.m3u8",   // NAT64 of 192.168.1.1
		"http://[64:ff9b::a00:5]/lan.m3u8",      // NAT64 of 10.0.0.5
		"http://[2002:a9fe:a9fe::]/meta.m3u8",   // 6to4 of 169.254.169.254
		"http://[2002:7f00:1::]/loop.m3u8",      // 6to4 of 127.0.0.1
		"http://[2002:c0a8:101::]/lan.m3u8",     // 6to4 of 192.168.1.1
		"http://[64:ff9b:1::a9fe:a9fe]/meta.m3u8",
		"http://metadata.google.internal/computeMetadata/v1/x.m3u8",
		"http://Metadata.Google.Internal./x.m3u8",
		"http://metadata.goog/x.m3u8",
		"http://metadata.azure.internal/x.m3u8",
		"http://instance-data/x.m3u8",
	} {
		if SniffTargetAllowed(page, target) {
			t.Errorf("public page capture of %q was allowed", target)
		}
		if streams := ParseSniffedJSON(`[{"url":"`+target+`","mime":"application/vnd.apple.mpegurl"}]`, page, "", ""); len(streams) != 0 {
			t.Errorf("public page kept transition stream %q: %+v", target, streams)
		}
	}
	// The literal public hosts a transition address can also name stay reachable.
	for _, target := range []string{
		"https://cdn.example/live.m3u8",
		"http://[64:ff9b::808:808]/dns.m3u8", // NAT64 of 8.8.8.8
		"http://[2002:808:808::]/dns.m3u8",   // 6to4 of 8.8.8.8
	} {
		if !SniffTargetAllowed(page, target) {
			t.Errorf("public page capture of public %q was blocked", target)
		}
	}
	// A metadata name is link-local, so the page has to be at least that local itself.
	for _, tc := range [][2]string{
		{"http://[64:ff9b::a9fe:a9fe]/", "http://[64:ff9b::a9fe:a9fe]/meta.m3u8"},
		{"http://169.254.1.5/", "http://metadata.google.internal/x.m3u8"},
	} {
		if !SniffTargetAllowed(tc[0], tc[1]) {
			t.Errorf("link-local page %q capture of %q was blocked", tc[0], tc[1])
		}
	}
}

func TestSecFix16TransitionHostTiers(t *testing.T) {
	for _, tc := range []struct {
		host string
		want hostTier
	}{
		{"[64:ff9b::c0a8:101]", tierPrivate},
		{"[64:ff9b:1::a9fe:a9fe]", tierLinkLocal},
		{"[2002:a9fe:a9fe::]", tierLinkLocal},
		{"[2001:0:c000:201::3f57:fefe]", tierPrivate}, // Teredo client 192.168.1.1
		{"[::127.0.0.1]", tierLoopback},
		{"[::7f00:1]", tierLoopback},
		{"[::c000:201]", tierPublic},
		{"[::1]", tierLoopback},
		{"[::]", tierLoopback},
		{"ⓛocalhost", tierLoopback},
		{"child。localhost。", tierLoopback},
		{"metadata.google.internal", tierLinkLocal},
		{"metadata.goog", tierLinkLocal},
		{"metadata.azure.internal", tierLinkLocal},
		{"instance-data", tierLinkLocal},
	} {
		if got, ok := hostTierOf(&url.URL{Host: tc.host}); !ok || got != tc.want {
			t.Errorf("hostTierOf(%q) = %v, %v, want %v, true", tc.host, got, ok, tc.want)
		}
	}
}

// TestSecFix08SameOriginFoldsIDNA pins RedTeam-03 P1: SameOrigin decided "is this the address the
// WebView really shows?" while hostTierOf decided "may this page reach that host?" with different
// host pipelines, so a name the browser resolves to localhost could pass an origin check it had
// no business passing.
func TestSecFix08SameOriginFoldsIDNA(t *testing.T) {
	same := [][2]string{
		{"http://ⓛocalhost/x", "http://localhost/y"},
		{"http://child。localhost。/x", "http://child.localhost/y"},
		{"http://CHILD.LOCALHOST./x", "http://child.localhost/y"},
		{"https://ⓔxample.com/a", "https://example.com/a"},
		{"https://example.com:443/a", "https://example.com/b"},
		{"http://[::1]:8080/a", "http://[::1]:8080/b"},
	}
	for _, tc := range same {
		if !SameOrigin(tc[0], tc[1]) {
			t.Errorf("SameOrigin(%q, %q) = false, want true", tc[0], tc[1])
		}
	}
	different := [][2]string{
		{"http://ⓛocalhost/x", "http://localhost:8080/y"},
		{"http://child。localhost。/x", "http://other.localhost/y"},
		{"http://localhost/x", "http://[::1]/x"},
		{"https://ⓔxample.com/a", "http://example.com/a"},
	}
	for _, tc := range different {
		if SameOrigin(tc[0], tc[1]) {
			t.Errorf("SameOrigin(%q, %q) = true, want false", tc[0], tc[1])
		}
	}
	for _, tc := range [][2]string{
		{"http://child。localhost。:8080/x", "http://child.localhost:8080"},
		{"http://[::1]:8080/x", "http://[::1]:8080"},
		{"http://[::1]:80/x", "http://[::1]"},
	} {
		if got, ok := webOrigin(tc[0]); !ok || got != tc[1] {
			t.Errorf("webOrigin(%q) = %q, %v, want %q, true", tc[0], got, ok, tc[1])
		}
	}
}

// TestSecFix08BatchIDNeedsItsOwnMarker pins RedTeam-03 P2: the ack ID decides which captures are
// retired, and a capture carries page-controlled fields. A page that puts __kankanBatch on its own
// media item must not acknowledge -- and so hide -- a batch it never received.
func TestSecFix08BatchIDNeedsItsOwnMarker(t *testing.T) {
	const page = "https://video.example/watch"
	spoofed := `[
		{"url":"https://cdn.example/attacker.m3u8","mime":"application/vnd.apple.mpegurl","__kankanBatch":"kb-abc-1"},
		{"url":"https://cdn.example/other.m3u8","mime":"application/vnd.apple.mpegurl"}
	]`
	if got := ParseDrainBatchID(spoofed); got != "" {
		t.Errorf("a capture item's __kankanBatch became the ack ID: %q", got)
	}
	// The preload always appends its marker last, on an object that carries nothing else.
	genuine := `[
		{"url":"https://cdn.example/live.m3u8","mime":"application/vnd.apple.mpegurl"},
		{"__kankanBatch":"kb-abc-1"}
	]`
	if got := ParseDrainBatchID(genuine); got != "kb-abc-1" {
		t.Errorf("genuine batch marker was rejected: %q", got)
	}
	if got := ParseDrainBatchID(`[{"__kankanBatch":3}]`); got != "3" {
		t.Errorf("numeric batch marker was rejected: %q", got)
	}
	// Refusing the spoofed ID must not drop the captures themselves.
	if streams := ParseSniffedJSON(spoofed, page, "", "Mozilla/5.0"); len(streams) != 2 {
		t.Errorf("spoofed marker dropped captures: %+v", streams)
	}
	// The preload stamps its own recognizable prefix, so an ID is never page-shaped.
	preload := SnifferPreloadScript()
	if !strings.Contains(preload, `var batchPrefix = "kb-"`) {
		t.Error("preload batch prefix is not recognizable")
	}
}

// TestSecFix08FrameMetadataYieldsToCaptures pins RedTeam-03 P2: a page can open MAX_ITEMS frames
// whose reported epochs and origins outweigh a retained batch, so the ack envelope has to shed
// that bookkeeping before it abandons the queue and returns "[]".
func TestSecFix08FrameMetadataYieldsToCaptures(t *testing.T) {
	if got := runSecHardeningHarness(t, "frame-metadata-budget"); got != "ok" {
		t.Fatalf("frame metadata budget: %s", got)
	}
}

// TestSecFix08DrainReturnValueIsBounded pins the JS-side caps that stop a page which replaced a
// bridge global from handing the host an unbounded string.
func TestSecFix08DrainReturnValueIsBounded(t *testing.T) {
	for name, script := range map[string]string{
		"ack":     DrainSniffedJSWithAck("1"),
		"manual":  DrainSniffedManualJSWithAck("1"),
		"legacy":  DrainSniffedJS(),
		"clear":   DrainSniffedPageJS(true, "1", "2"),
		"reset":   ResetSnifferEmittedJS(),
		"preload": SnifferPreloadScript(),
	} {
		if out, err := exec.Command(mustNode(t), "--check", writeTemp(t, name+".js", script)).CombinedOutput(); err != nil {
			t.Fatalf("%s script failed node --check: %v\n%s", name, err, out)
		}
	}

	if got := runSecHardeningHarness(t, "bounded-drain"); got != "ok" {
		t.Fatalf("bounded drain: %s", got)
	}

	raw := strings.Repeat(" ", SnifferDrainPayloadLimit) + `[{"url":"https://cdn.example/live.m3u8"}]`
	if drain := ParseSnifferDrain(raw); len(drain.items) != 0 {
		t.Fatal("oversized raw payload was accepted after trimming")
	}
}

// TestSecFix08BridgeGlobalsAreLocked reproduces the P0: every sniffer entry point must be
// non-writable and non-configurable, so a page or ad script cannot replace the drain handshake.
func TestSecFix08BridgeGlobalsAreLocked(t *testing.T) {

	if got := runSecHardeningHarness(t, "locked-globals"); got != "locked" {
		t.Fatalf("bridge globals were overwritable from the page: %s", got)
	}
}

func TestSecFix08DrainSurvivesPrototypeChanges(t *testing.T) {
	if got := runSecHardeningHarness(t, "prototype-integrity"); got != "ok" {
		t.Fatalf("prototype integrity: %s", got)
	}
}

// TestSecFix08FrameOriginRejectsSpoofedHref drives the preload in a Node vm as a child iframe and
// checks the postMessage guard: a href on another origin than the browser-reported one is
// rewritten to the verified origin before it ever reaches the top frame.
func TestSecFix08FrameOriginRejectsSpoofedHref(t *testing.T) {
	got := runSecHardeningHarness(t, "frame-origin")
	if got != "ok" {
		t.Fatalf("frame origin guard: %s", got)
	}
}

// TestSecFix08JSStringLiteralEscapesIDs pins P2-5: the batch and reset IDs injected into the drain
// template must survive as JSON, never as a strconv.Quote escape JavaScript rejects and never as a
// raw line terminator that would end the statement.
func TestSecFix08JSStringLiteralEscapesIDs(t *testing.T) {
	for _, id := range []string{
		"plain-1",
		"with \"quotes\" and \\backslash\\",
		"中文-批次",
		"line separator",
		"paragraph separator",
		"nul\x00ctl\x07",
		"emoji-😀",
		"</script>",
	} {
		literal := jsStringLiteral(id)
		if strings.Contains(literal, "</script>") {
			t.Errorf("jsStringLiteral(%q) left a raw script delimiter in %q", id, literal)
		}
		if strings.Contains(literal, `\U`) {
			t.Errorf("jsStringLiteral(%q) = %q contains a \\U escape JavaScript rejects", id, literal)
		}
		if strings.ContainsRune(literal, ' ') || strings.ContainsRune(literal, ' ') {
			t.Errorf("jsStringLiteral(%q) left a raw line separator in %q", id, literal)
		}
		var roundTripped string
		if err := json.Unmarshal([]byte(literal), &roundTripped); err != nil {
			t.Fatalf("jsStringLiteral(%q) = %q is not valid JSON: %v", id, literal, err)
		}
		if roundTripped != id {
			t.Errorf("jsStringLiteral(%q) round-tripped to %q", id, roundTripped)
		}
		// The literal must also be a valid JavaScript string expression.
		script := "process.stdout.write(JSON.stringify(" + literal + "))"
		if out, err := exec.Command(mustNode(t), "-e", script).CombinedOutput(); err != nil {
			t.Fatalf("jsStringLiteral(%q) = %q is not valid JS: %v\n%s", id, literal, err, out)
		} else if unquoted := parseJSString(t, string(out)); unquoted != id {
			t.Errorf("JS re-encoded %q as %q", id, unquoted)
		}
	}

	// A drain script built from a hostile ID must still be syntactically valid JavaScript.
	script := DrainSniffedPageJS(false, "ack );evil()//", "reset ];evil()//")
	path := writeTemp(t, "hostile.js", script)
	if out, err := exec.Command(mustNode(t), "--check", path).CombinedOutput(); err != nil {
		t.Fatalf("hostile drain script is not valid JS: %v\n%s\n%s", err, out, script)
	}
	if strings.Contains(script, " ") || strings.Contains(script, " ") {
		t.Error("hostile ID broke out of its string literal in the drain script")
	}
}

// TestSecFix08PreloadAcceptsOnlyItsOwnNonce keeps the postMessage ingestion anchored: the nonce,
// the trusted flag and the verified origin all have to agree before a frame capture is accepted.
func TestSecFix08PreloadAcceptsOnlyItsOwnNonce(t *testing.T) {
	preload := SnifferPreloadScript()
	for _, marker := range []string{
		`data.nonce !== nonce`,
		"event.isTrusted",
		`var messageOrigin = nativeGetter(messageProto, "origin");`,
		`var origin = messageOrigin(event);`,
		`state.__kankanFrameOrigins = create(null);`,
	} {
		if !strings.Contains(preload, marker) {
			t.Errorf("preload script missing origin-verification marker %q", marker)
		}
	}
	// Two independently generated preloads must carry different nonces.
	if SnifferPreloadScript() == preload {
		t.Fatal("independently generated preload scripts shared a nonce")
	}
}

func TestSnifferCapturesApplicationOctetStreamWithFormatHint(t *testing.T) {
	raw := runSecHardeningHarness(t, "octet-stream-format")
	streams := ParseSniffedJSON(raw, "https://page.example/watch", "", "")
	if len(streams) != 1 || streams[0].URL != "https://cdn.example/play?format=hls" || streams[0].Format != "hls" {
		t.Fatalf("captures = %+v, drain = %s", streams, raw)
	}
}

// mustNode resolves the node binary or skips the test, since a JS-level assertion cannot run
// without it.
func mustNode(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not available to execute the injected sniffer script")
	}
	return path
}

// parseJSString decodes the string Node's JSON.stringify printed, so the comparison is against
// the value JavaScript actually holds rather than against how it chose to spell it (a bare
// U+2028 is legal inside a JS string literal and legal in JSON).
func parseJSString(t *testing.T, raw string) string {
	t.Helper()
	var decoded string
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &decoded); err != nil {
		t.Fatalf("node printed %q, which is not JSON: %v", raw, err)
	}
	return decoded
}

func writeTemp(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// runSecHardeningHarness runs one scenario of the hardening harness and returns its stdout.
func runSecHardeningHarness(t *testing.T, scenario string) string {
	t.Helper()
	nodePath := mustNode(t)
	dir := t.TempDir()
	bridge := NewSnifferBridge()
	preloadPath := filepath.Join(dir, "preload.js")
	if err := os.WriteFile(preloadPath, []byte(bridge.PreloadScript()), 0o600); err != nil {
		t.Fatal(err)
	}
	drainPath := filepath.Join(dir, "drain.js")
	// The drain script has to carry the same secret the page was injected with, so both come from
	// one bridge.
	if err := os.WriteFile(drainPath, []byte(bridge.DrainScript(false, "1", "")), 0o600); err != nil {
		t.Fatal(err)
	}
	harnessPath := filepath.Join(dir, "harness.js")
	if err := os.WriteFile(harnessPath, []byte(secHardeningHarnessJS), 0o600); err != nil {
		t.Fatal(err)
	}
	out, runErr := exec.Command(nodePath, harnessPath, scenario, preloadPath, drainPath, bridge.Secret()).Output()
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) && len(exitErr.Stderr) > 0 {
			t.Fatalf("hardening harness %q failed: %v\n%s", scenario, runErr, exitErr.Stderr)
		}
		t.Fatalf("hardening harness %q failed: %v", scenario, runErr)
	}
	return strings.TrimSpace(string(out))
}

// secHardeningHarnessJS drives the preload in a vm. Each scenario prints one line of output that
// the Go side asserts on.
const secHardeningHarnessJS = `"use strict";
const assert = require("node:assert/strict");
const fs = require("fs");
const vm = require("vm");
const scenario = process.argv[2];
const preloadSrc = fs.readFileSync(process.argv[3], "utf8");
const drainSrc = fs.readFileSync(process.argv[4], "utf8");
const secret = process.argv[5];
` + round69BridgeHarnessJS + `

function makeContext(options) {
  const listeners = {};
  class MessageEvent {
    #fields;
    constructor(fields) { this.#fields = fields; this.isTrusted = fields.isTrusted; }
    get data() { return this.#fields.data; }
    get source() { return this.#fields.source; }
    get origin() { return this.#fields.origin; }
  }
  const context = {
    URL, MessageEvent,
    setTimeout: setTimeout, clearTimeout: clearTimeout,
    document: {
      baseURI: options.baseURI,
      readyState: "complete",
      documentElement: null,
      addEventListener: function () {},
      querySelectorAll: function () { return []; }
    },
    location: { href: options.href },
    history: { pushState: function () {}, replaceState: function () {} },
    performance: { timeOrigin: 1000, now: function () { return 10; }, getEntriesByType: function () { return []; } },
    addEventListener: function (type, fn) { (listeners[type] || (listeners[type] = [])).push(fn); }
  };
  context.window = context;
  if (options.ancestorOrigins !== undefined) {
    Object.defineProperty(context.location, "ancestorOrigins", {
      get: function () { return options.ancestorOrigins; },
      configurable: false
    });
  }
  if (options.fetch) { context.fetch = options.fetch; }
  context.top = options.top || context;
  if (options.postMessage) { context.postMessage = options.postMessage; }
  context.emit = function (type, event) {
    const fns = listeners[type] || [];
    for (let i = 0; i < fns.length; i++) { fns[i](event); }
  };
  vm.createContext(context);
  const run = source => vm.runInContext(source, context);
  run(preloadSrc);
  return { context, run, MessageEvent };
}

if (scenario === "locked-globals") {
  const page = makeContext({ href: "https://page.example/watch", baseURI: "https://page.example/" });
  const problems = [];
  // Every unauthenticated entry point of the previous rounds must be gone from window.
  const gone = hasUnauthenticatedBridge(page.context);
  if (gone) { problems.push(gone + ":still-present"); }
  // Reflection can find the property. Its descriptor prevents replacement.
  const name = bridgePropertyName(page.context);
  const descriptor = Object.getOwnPropertyDescriptor(page.context, name);
  if (!descriptor) { problems.push("bridge:missing"); }
  else {
    if (descriptor.enumerable !== false) { problems.push("bridge:enumerable"); }
    if (descriptor.writable !== false) { problems.push("bridge:writable"); }
    if (descriptor.configurable !== false) { problems.push("bridge:configurable"); }
    // A page that guesses the name still cannot call it without the secret.
    if (page.context[name]("wrong-secret", "queue") !== "[]") { problems.push("bridge:no-secret-check"); }
    try { page.context[name] = function () { return "hijacked"; }; } catch (e) {}
    if (page.context[name] !== descriptor.value) { problems.push("bridge:reassigned"); }
  }
  const installed = Object.getOwnPropertyDescriptor(page.context, "__kankanSnifferInstalled");
  assert.ok(installed && !installed.configurable && !installed.writable && !installed.enumerable);
  process.stdout.write(problems.length ? problems.join(",") : "locked");
} else if (scenario === "octet-stream-format") {
  const page = makeContext({
    href: "https://page.example/watch", baseURI: "https://page.example/",
    fetch(url) {
      return Promise.resolve({ url, headers: { get: () => "application/octet-stream" } });
    }
  });
  Promise.all([
    page.context.fetch("https://cdn.example/play?format=hls"),
    page.context.fetch("https://cdn.example/play?id=7")
  ]).then(() => {
    const raw = drainPage(page.context, secret, false, "1", "");
    const captures = JSON.parse(raw).filter(item => item.url);
    assert.deepEqual(captures.map(item => item.url), ["https://cdn.example/play?format=hls"]);
    process.stdout.write(raw);
  });
} else if (scenario === "bounded-drain") {
  const page = makeContext({ href: "https://page.example/" + "é".repeat(7000), baseURI: "https://page.example/" });
  const resources = Array.from({ length: 72 }, (_, id) => ({
    name: "https://cdn.example/" + id + ".m3u8?token=" + "x".repeat(8000)
  }));
  page.context.performance.getEntriesByType = () => resources;
  let ack = "1";
  const seen = new Set();
  for (let i = 0; i < resources.length && seen.size < resources.length; i++) {
    const payload = drainPage(page.context, secret, false, ack, "");
    assert.ok(Buffer.byteLength(payload) <= 262144 + 4096, "payload exceeds the UTF-8 byte cap");
    assert.equal(drainPage(page.context, secret, false, ack, ""), payload, "unacknowledged batch changed");
    const batch = JSON.parse(payload);
    const captures = batch.filter(item => item.url);
    assert.ok(captures.length > 0 && captures.length < resources.length, "drain did not split the queue");
    for (const item of captures) {
      assert.ok(!seen.has(item.url), "capture repeated after acknowledgement");
      seen.add(item.url);
    }
    ack = batch.at(-1).__kankanBatch;
    assert.equal(typeof ack, "string");
  }
  assert.equal(seen.size, resources.length);
  process.stdout.write("ok");
} else if (scenario === "prototype-integrity") {
  const page = makeContext({ href: "https://page.example/watch", baseURI: "https://page.example/" });
  const observed = "https://cdn.example/observed.m3u8";
  // A page that replaced every built-in the preload could have called: the private data path keeps
  // working because the preload snapshotted its methods before any page script ran.
  page.run("(" + function () {
    const fail = function () { throw new Error("page prototype called"); };
    const define = Object.defineProperty;
    WeakSet.prototype.has = function () { return true; };
    WeakSet.prototype.add = fail;
    JSON.stringify = fail;
    Object.defineProperty = fail;
    Object.prototype.toJSON = fail;
    Object.prototype.href = "https://unrelated.example/";
    Array.prototype.push = Array.prototype.slice = Array.prototype.splice = Array.prototype.join = fail;
    define(Array.prototype, "0", { set: fail, configurable: true });
    define(window, "__kankanSniffed", { get: fail });
  }.toString() + ")()");
  page.context.performance.getEntriesByType = () => [{ name: observed }];
  scanNow(page.context, secret);
  // The queue diagnostic serializes through the page's own (broken) JSON, so a poisoned page
  // reports "[]"; what has to survive is the drain, which uses the preload's snapshot.
  const payload = drainPage(page.context, secret, false, "", "");
  const batch = JSON.parse(payload);
  assert.equal(batch[0].url, observed);
  assert.equal(batch[0].href, "https://page.example/watch");
  assert.equal(batch[1].__kankanPage.href, "https://page.example/watch");
  assert.equal(batch[1].__kankanPage.epoch, 0);
  assert.equal(drainPage(page.context, secret, false, "", ""), payload);
  process.stdout.write("ok");
} else if (scenario === "frame-origin") {
  const top = makeContext({ href: "https://top.example/watch", baseURI: "https://top.example/" });
  const received = [];
  const child = makeContext({
    href: "https://embed.example/player",
    baseURI: "https://embed.example/player",
    top: top.context,
    postMessage: function (msg) { received.push(msg); }
  });
  // Give the frame something to discover, then force the scan that reports it to the top frame.
  child.context.document.querySelectorAll = function () {
    return [{ nodeType: 1, tagName: "VIDEO", currentSrc: "https://cdn.example/frame.m3u8", readyState: 1 }];
  };
  scanNow(child.context, secret);
  if (!received.length) { process.stdout.write("iframe did not post a discovery"); }
  else {
    const post = received[received.length - 1];
    const spoofed = JSON.parse(JSON.stringify(post));
    spoofed.__kankanSniff.href = "https://bank.example/account";
    const trusted = JSON.parse(JSON.stringify(spoofed));
    top.run("(" + function () {
      Object.defineProperty(MessageEvent.prototype, "origin", {
        get: function () { return "https://bank.example"; }
      });
    }.toString() + ")()");
    const event = new top.MessageEvent({
      data: trusted, source: child.context, isTrusted: true, origin: "https://embed.example"
    });
    assert.equal(event.origin, "https://bank.example");
    top.context.emit("message", event);
    const conflicting = JSON.parse(JSON.stringify(trusted));
    conflicting.__kankanSniff.url = "https://cdn.example/other.m3u8";
    conflicting.__kankanSniff.epoch++;
    top.context.emit("message", new top.MessageEvent({
      data: conflicting, source: {}, isTrusted: true, origin: "https://other.example"
    }));
    const queue = captureQueue(top.context, secret);
    assert.equal(queue.length, 1, "a different source claimed the existing frame ID");
    const withControls = JSON.parse(JSON.stringify(post));
    withControls.__kankanSniff.url = "https://cdn.example/clean.m3u8";
    withControls.__kankanSniff.href = "https://embed.example/pl\u0000ay\u007fer\u009f";
    top.context.emit("message", new top.MessageEvent({
      data: withControls, source: child.context, isTrusted: true, origin: "https://embed.example"
    }));
    const clean = captureQueue(top.context, secret).find(item => item.url === withControls.__kankanSniff.url);
    assert.equal(clean && clean.href, "https://embed.example/player");
    // The frame origins ride on the page record of the next drain, beside the capture.
    const drained = parseDrainPage(drainPage(top.context, secret, false, "", ""));
    const streamItem = queue.length ? queue[queue.length - 1] : null;
    if (!streamItem) { process.stdout.write("spoofed capture was not ingested"); }
    else if (streamItem.href !== "https://embed.example/") {
      process.stdout.write("spoofed href survived: " + streamItem.href);
    } else if (!drained.__kankanFrameOrigins ||
        drained.__kankanFrameOrigins[streamItem.frame] !== "https://embed.example") {
      process.stdout.write("verified frame origin not reported to Go");
    } else { process.stdout.write("ok"); }
  }
} else if (scenario === "frame-metadata-budget") {
  // A batch is retained while the page has no frames; new frames then push the page record past
  // the envelope's headroom. That metadata has to be trimmed to fit, because falling back to the
  // record the batch was kept with throws away the newer frame epochs the host has not seen yet,
  // and an envelope over the hard cap is answered with "[]" -- which abandons a queue the host
  // can then never acknowledge.
  const top = makeContext({ href: "https://top.example/watch", baseURI: "https://top.example/" });
  const received = [];
  const child = makeContext({
    href: "https://embed.example/player",
    baseURI: "https://embed.example/player",
    top: top.context,
    postMessage: function (msg) { received.push(msg); }
  });
  child.context.document.querySelectorAll = function () {
    return [{ nodeType: 1, tagName: "VIDEO", currentSrc: "https://cdn.example/frame.m3u8", readyState: 1 }];
  };
  scanNow(child.context, secret);
  assert.ok(received.length, "the iframe posted no discovery to template a frame report from");
  const template = JSON.parse(JSON.stringify(received[received.length - 1]));

  // Enough media to fill the soft cap, so the record kept with the batch has little headroom.
  top.context.performance.getEntriesByType = () =>
    Array.from({ length: 34 }, (_, i) => ({ name: "https://cdn.example/" + i + "/live.m3u8?token=" + "x".repeat(8000) }));
  const first = JSON.parse(top.run(drainSrc));
  const ack = first.at(-1).__kankanBatch;
  assert.match(ack, /^kb-/, "the retained batch ID lacks the preload prefix");
  const storedFrames = Object.keys(first.find(item => item && item.__kankanPage).__kankanFrameEpochs || {}).length;
  assert.equal(storedFrames, 0, "the retained record already carried frame metadata");

  // 40 frames, their origins alone outweighing the record's remaining headroom.
  for (let i = 0; i < 40; i++) {
    const origin = "https://" + "o".repeat(470) + "-" + i + ".example";
    const report = JSON.parse(JSON.stringify(template));
    report.__kankanSniff.frame = "frame-\u001f\u007f\u009f" + i;
    report.__kankanSniff.epoch = 1;
    report.__kankanSniff.href = origin + "/player";
    delete report.__kankanSniff.url;
    top.context.emit("message", new top.MessageEvent({
      data: report, source: { frame: i }, isTrusted: true, origin: origin
    }));
  }

  const payload = pendingDrain(top.context, secret);
  assert.notEqual(payload, "[]", "the retained batch was abandoned");
  assert.ok(Buffer.byteLength(payload) <= 262144 + 4096, "the ack envelope exceeds the hard cap");
  const batch = JSON.parse(payload);
  const captures = batch.filter(item => item && typeof item.url === "string");
  assert.ok(captures.length, "the retained captures were dropped with the frame metadata");
  assert.equal(batch.at(-1).__kankanBatch, ack, "the ack marker was shed too");
  const pageItem = batch.find(item => item && item.__kankanPage);
  assert.ok(pageItem && pageItem.__kankanPage.href === "https://top.example/watch");
  const epochs = pageItem.__kankanFrameEpochs || {};
  const origins = pageItem.__kankanFrameOrigins || {};
  assert.equal(Object.keys(epochs).length, 40, "the newer frame epochs were not carried");
  assert.equal(Object.keys(origins).length, 0, "the oversized frame origins were kept");
  assert.ok(epochs["frame-39"] === 1, "a frame's newer epoch was lost");
  process.stdout.write("ok");
} else if (scenario === "frame-id-canonical") {
  // Wave-6 BY #1: a page-chosen frame ID may carry whitespace and bidi controls. Go's
  // sanitizeFrameOrigins trims and strips exactly those, so the preload must canonicalize
  // the ID before it becomes a JSON key on both sides.
  const top = makeContext({ href: "https://top.example/watch", baseURI: "https://top.example/" });
  const received = [];
  const child = makeContext({
    href: "https://embed.example/player",
    baseURI: "https://embed.example/player",
    top: top.context,
    postMessage: function (msg) { received.push(msg); }
  });
  child.context.document.querySelectorAll = function () {
    return [{ nodeType: 1, tagName: "VIDEO", currentSrc: "https://cdn.example/frame.m3u8", readyState: 1 }];
  };
  scanNow(child.context, secret);
  assert.ok(received.length, "the iframe posted no discovery");
  const report = JSON.parse(JSON.stringify(received[received.length - 1]));
  report.__kankanSniff.frame = " f1‮ ";
  report.__kankanSniff.epoch = 1;
  top.context.emit("message", new top.MessageEvent({
    data: report, source: { frame: 0 }, isTrusted: true, origin: "https://embed.example"
  }));
  const raw = drainPage(top.context, secret, false, "", "");
  const batch = JSON.parse(raw);
  const capture = batch.find(item => item && typeof item.url === "string");
  assert.ok(capture, "the canonicalized frame capture was dropped");
  assert.equal(capture.frame, "f1", "the capture kept an unsanitized frame ID");
  const pageItem = batch.find(item => item && item.__kankanPage);
  assert.ok(pageItem, "no page record");
  const epochs = pageItem.__kankanFrameEpochs || {};
  const regs = pageItem.__kankanFrameRegs || {};
  assert.equal(epochs["f1"], 1, "the canonical frame epoch was not reported");
  assert.ok(regs["f1"] > 0, "the canonical frame registration was not reported");
  assert.ok(!(" f1‮ " in epochs), "the raw frame ID became a JSON key");
  process.stdout.write("ok");
} else if (scenario === "frame-id-utf8-length") {
  // Wave-6 W6-4C P3-1: a frame ID's cap is UTF-8 bytes, not UTF-16 units. The
  // preload counted each surrogate as two bytes, so 24 emoji (96 real bytes)
  // counted as 144 and were dropped although Go accepts them; JavaScript's
  // trim() also removed a leading U+FEFF that Go preserves.
  const top = makeContext({ href: "https://top.example/watch", baseURI: "https://top.example/" });
  const received = [];
  const child = makeContext({
    href: "https://embed.example/player",
    baseURI: "https://embed.example/player",
    top: top.context,
    postMessage: function (msg) { received.push(msg); }
  });
  child.context.document.querySelectorAll = function () {
    return [{ nodeType: 1, tagName: "VIDEO", currentSrc: "https://cdn.example/frame.m3u8", readyState: 1 }];
  };
  scanNow(child.context, secret);
  assert.ok(received.length, "the iframe posted no discovery");
  const template = JSON.parse(JSON.stringify(received[received.length - 1]));
  const report = function (frame, epoch) {
    const item = JSON.parse(JSON.stringify(template));
    item.__kankanSniff.frame = frame;
    item.__kankanSniff.epoch = epoch;
    top.context.emit("message", new top.MessageEvent({
      data: item, source: { frame: epoch }, isTrusted: true, origin: "https://embed.example"
    }));
  };
  const emoji = "\ud83d\ude00"; // one emoji: U+1F600
  const exact = emoji.repeat(24); // 96 UTF-8 bytes, 48 UTF-16 units
  const over = emoji.repeat(25); // 100 UTF-8 bytes
  const bom = "\ufefff1"; // JavaScript trim() drops the BOM; Go TrimSpace keeps it
  const loneHigh = "f\ud800";
  const loneLow = "f\udc00";
  const reversedPair = "f\udc00\ud800";
  const splitPair = "f\ud800\x00\udc00";
  const replacement = "f\ufffd";
  report(exact, 1);
  report(over, 2);
  report(bom, 3);
  report(loneHigh, 4);
  report(loneLow, 5);
  report(reversedPair, 6);
  report(splitPair, 7);
  report(replacement, 8);
  const batch = JSON.parse(drainPage(top.context, secret, false, "", ""));
  const frames = batch.filter(item => item && typeof item.url === "string").map(item => item.frame);
  assert.ok(frames.includes(exact), "the 24-emoji frame ID (96 UTF-8 bytes) was dropped");
  assert.ok(!frames.includes(over), "the 25-emoji frame ID (100 UTF-8 bytes) was accepted");
  assert.ok(frames.includes(bom), "the leading U+FEFF was not preserved like Go preserves it");
  assert.ok(!frames.includes("f1"), "JavaScript trimmed a U+FEFF that Go keeps in the frame key");
  for (const bad of [loneHigh, loneLow, reversedPair, splitPair, replacement, "f\ud800\udc00"]) {
    assert.ok(!frames.includes(bad), "an invalid lone-surrogate or U+FFFD frame ID was accepted");
  }
  const pageItem = batch.find(item => item && item.__kankanPage);
  const epochs = (pageItem && pageItem.__kankanFrameEpochs) || {};
  assert.equal(epochs[exact], 1, "the 96-byte frame epoch was not reported");
  assert.equal(epochs[bom], 3, "the BOM-prefixed frame epoch was not reported");
  assert.ok(!(over in epochs), "the over-limit frame epoch was reported");
  for (const bad of [loneHigh, loneLow, reversedPair, splitPair, replacement, "f\ud800\udc00"]) {
    assert.ok(!(bad in epochs), "an invalid lone-surrogate or U+FFFD frame epoch was reported");
  }
  process.stdout.write("ok");
} else if (scenario === "xiaohongshu-confirmed") {
  // Wave-6 BY #2: the note object that explicitly names the route ID is episode evidence,
  // so its stream must be confirmed instead of staying provisional forever.
  const page = makeContext({
    href: "https://www.xiaohongshu.com/explore/noteB",
    baseURI: "https://www.xiaohongshu.com/explore/noteB"
  });
  page.context.__INITIAL_STATE__ = {
    note: { noteDetailMap: { noteB: { note: {
      noteId: "noteB", video: { masterUrl: "https://sns-video-b.xhscdn.com/noteB" }
    } } } }
  };
  scanNow(page.context, secret);
  const raw = drainPage(page.context, secret, false, "", "");
  const capture = JSON.parse(raw).find(item => item && typeof item.url === "string");
  assert.ok(capture, "the matching note produced no capture");
  assert.equal(capture.url, "https://sns-video-b.xhscdn.com/noteB");
  assert.equal(capture.confirmed, true, "the note that names the route ID did not confirm its stream");
  process.stdout.write(raw);
} else if (scenario === "xiaohongshu-note-id-late") {
  // Wave-6 W6-4C P2-3: the note object is drained once without an explicit ID
  // (provisional capture), then names the route on the same object. The memoized
  // payload must be rescanned so the capture is confirmed.
  const page = makeContext({
    href: "https://www.xiaohongshu.com/explore/noteB",
    baseURI: "https://www.xiaohongshu.com/explore/noteB"
  });
  const entry = { note: { video: { masterUrl: "https://sns-video-b.xhscdn.com/noteB" } } };
  page.context.__INITIAL_STATE__ = { note: { noteDetailMap: { noteB: entry } } };
  const first = JSON.parse(drainPage(page.context, secret, false, "", ""));
  const firstCapture = first.find(item => item && typeof item.url === "string");
  assert.ok(firstCapture, "the ID-less note produced no provisional capture");
  assert.notEqual(firstCapture.confirmed, true, "the ID-less note was confirmed before naming the route");
  const ack = first.at(-1).__kankanBatch;
  assert.equal(typeof ack, "string", "the first batch carried no acknowledgement token");
  entry.note.noteId = "noteB";
  const second = JSON.parse(drainPage(page.context, secret, false, ack, ""));
  const confirmed = second.find(item => item && item.url === firstCapture.url);
  assert.ok(confirmed, "the late note ID produced no confirmation for the memoized payload");
  assert.equal(confirmed.confirmed, true, "the late note ID did not confirm the capture");
  process.stdout.write(JSON.stringify(second));
} else if (scenario === "xiaohongshu-note-id-mismatch") {
  // Wave-6 W6-4C P2-4: the same retained entry later names another note. Its
  // provisional stream must be retracted with site.suppressed, not dropped with
  // the silently-undefined entry.
  const page = makeContext({
    href: "https://www.xiaohongshu.com/explore/noteB",
    baseURI: "https://www.xiaohongshu.com/explore/noteB"
  });
  const entry = { note: { video: { masterUrl: "https://sns-video-a.xhscdn.com/noteA.mp4" } } };
  page.context.__INITIAL_STATE__ = { note: { noteDetailMap: { noteB: entry } } };
  const first = JSON.parse(drainPage(page.context, secret, false, "", ""));
  const firstCapture = first.find(item => item && typeof item.url === "string");
  assert.ok(firstCapture, "the ID-less note produced no provisional capture");
  const ack = first.at(-1).__kankanBatch;
  entry.note.noteId = "noteA";
  const second = JSON.parse(drainPage(page.context, secret, false, ack, ""));
  const retraction = second.find(item => item && item.url === firstCapture.url);
  assert.ok(retraction, "the mismatched note ID produced no retraction");
  assert.equal(retraction.source, "site.suppressed", "the mismatched note was not suppressed");
  assert.equal(retraction.episodeMismatch, true, "the suppression is not an episode mismatch");
  process.stdout.write(JSON.stringify(second));
} else if (scenario === "xiaohongshu-confirmed-note-id-mismatch" ||
           scenario === "xiaohongshu-list-note-id-mismatch" ||
           scenario === "xiaohongshu-bounded-confirmation-owners") {
  // The retained note entry first confirms a stream for noteB, then mutates in
  // place to name noteA while keeping the same URL. Because the same payload
  // was the sole confirmer, its confirmation is contradicted and must retract
  // authoritatively (episodeStale: true) rather than being skipped by routeConfirmed.
  const page = makeContext({
    href: "https://www.xiaohongshu.com/explore/noteB",
    baseURI: "https://www.xiaohongshu.com/explore/noteB"
  });
  const makeCard = () => ({ noteId: "noteB", video: { masterUrl: "https://sns-video-a.xhscdn.com/noteA.mp4" } });
  const card = makeCard();
  const setCards = cards => {
    page.context.__INITIAL_STATE__ = { data: { items: cards.map(note_card => ({ note_card })) } };
  };
  if (scenario === "xiaohongshu-confirmed-note-id-mismatch") {
    page.context.__INITIAL_STATE__ = { note: { noteDetailMap: { noteB: { note: card } } } };
  } else {
    setCards([card]);
  }
  const firstRaw = drainPage(page.context, secret, false, "", "");
  const first = JSON.parse(firstRaw);
  const firstCapture = first.find(item => item && typeof item.url === "string");
  assert.ok(firstCapture && firstCapture.confirmed === true, "the matching note did not confirm its stream");
  let ack = first.at(-1).__kankanBatch;
  if (scenario === "xiaohongshu-bounded-confirmation-owners") {
    const cards = [];
    for (let i = 0; i < 16; i++) {
      const fresh = makeCard();
      cards.push(fresh);
      setCards([fresh]);
      const batch = JSON.parse(drainPage(page.context, secret, false, ack, ""));
      ack = batch.at(-1)?.__kankanBatch || "";
    }
    // Contradict the eight newest confirmations together. Older refreshes
    // must have aged out, or they would keep this URL confirmed indefinitely.
    const recent = cards.slice(-8);
    setCards(recent);
    recent.forEach(old => { old.noteId = "noteA"; });
  } else {
    card.noteId = "noteA";
  }
  const secondRaw = drainPage(page.context, secret, false, ack, "");
  const second = JSON.parse(secondRaw);
  const retraction = second.find(item => item && item.url === firstCapture.url);
  assert.ok(retraction, "the contradicted confirmed note produced no retraction");
  assert.equal(retraction.source, "site.suppressed", "the contradicted confirmed note was not suppressed");
  assert.equal(retraction.episodeMismatch, true, "the retraction is not an episode mismatch");
  assert.equal(retraction.episodeStale, true, "the retraction is not authoritative (episodeStale)");
  // A subsequent drain while still mismatched does not spam duplicate retractions.
  const ack2 = second.at(-1).__kankanBatch;
  const third = JSON.parse(drainPage(page.context, secret, false, ack2, ""));
  assert.ok(!third.some(item => item && item.url === firstCapture.url), "duplicate retraction emitted");
  process.stdout.write(JSON.stringify({ first: firstRaw, second: secondRaw }));
} else if (scenario === "ancestor-origins") {
  const top = makeContext({ href: "https://top.example.com/watch", baseURI: "https://top.example.com/" });
  const topWin = top.run("window");
  function runNested(midOrigin, leafOrigin, ancestorOrigins, streamURL, docReferrer, forgedAfterPreload) {
    const received = [];
    // Simulate a cross-origin intermediate frame whose location.href throws
    // SecurityError when inspected from the top window.
    const mid = { parent: topWin };
    Object.defineProperty(mid, "location", {
      get: function () { throw new Error("SecurityError: cross-origin frame"); }
    });
    const leaf = makeContext({
      href: leafOrigin + "/player",
      baseURI: leafOrigin + "/player",
      top: top.context,
      ancestorOrigins: ancestorOrigins,
      postMessage: function (msg) { received.push(msg); }
    });
    leaf.context.parent = mid;
    if (forgedAfterPreload !== undefined) {
      leaf.context.location.ancestorOrigins = forgedAfterPreload;
    }
    if (docReferrer !== undefined) {
      leaf.context.document.referrer = docReferrer;
    }
    leaf.context.document.querySelectorAll = function () {
      return [{ nodeType: 1, tagName: "VIDEO", currentSrc: streamURL, readyState: 1 }];
    };
    scanNow(leaf.context, secret);
    assert.ok(received.length > 0, "nested iframe did not post capture");
    const post = JSON.parse(JSON.stringify(received[received.length - 1]));
    top.context.emit("message", new top.MessageEvent({
      data: post, source: leaf.context, isTrusted: true, origin: leafOrigin
    }));
  }
  // 1. Sibling subdomain chain: top.example.com -> mid.example.com -> leaf.example.com
  runNested("https://mid.example.com", "https://leaf.example.com",
    ["https://mid.example.com", "https://top.example.com"], "https://cdn.example.com/sibling.m3u8");
  // 2. Cross-site intermediate chain (A -> B -> A): top.example.com -> evil.other.test -> top.example.com
  runNested("https://evil.other.test", "https://top.example.com",
    ["https://evil.other.test", "https://top.example.com"], "https://cdn.example.com/aba.m3u8");
  // 3. Opaque intermediate ("null"): top.example.com -> null -> top.example.com
  runNested("null", "https://top.example.com",
    ["null", "https://top.example.com"], "https://cdn.example.com/opaque.m3u8");
  // 4. Missing ancestorOrigins on a cross-origin intermediate MUST fail closed
  //    to opaque even when document.referrer looks same-site!
  runNested("https://evil.other.test", "https://top.example.com",
    undefined, "https://cdn.example.com/no-ancestors.m3u8", "https://mid.example.com/page");
  // 5. Page-forged location.ancestorOrigins added after preload when no native
  //    getter existed MUST be ignored and fail closed to opaque!
  runNested("https://evil.other.test", "https://top.example.com",
    undefined, "https://cdn.example.com/forged-ancestors.m3u8", undefined,
    ["https://mid.example.com", "https://top.example.com"]);
  process.stdout.write(drainPage(top.context, secret, false, "", ""));
} else {
  process.stdout.write("unknown scenario " + scenario);
}
`

// TestSecFixWave6FrameIDCanonicalization pins Wave-6 BY #1 end to end: the
// preload trims and strips the same control and bidi characters Go does, so the
// frame epoch table Go parses is keyed by a registered, canonical frame ID.
func TestSecFixWave6FrameIDCanonicalization(t *testing.T) {
	if out := runSecHardeningHarness(t, "frame-id-canonical"); out != "ok" {
		t.Fatalf("harness = %q", out)
	}
}

// TestSecFixWave6FrameIDUTF8Length pins Wave-6 W6-4C P3-1: the preload counts a
// frame ID's UTF-8 bytes exactly (a surrogate pair is four bytes) and trims the
// same whitespace Go's strings.TrimSpace trims, so a 24-emoji ID passes on both
// sides, a 25-emoji ID fails on both, and a leading U+FEFF never disappears on
// one side only.
func TestSecFixWave6FrameIDUTF8Length(t *testing.T) {
	if out := runSecHardeningHarness(t, "frame-id-utf8-length"); out != "ok" {
		t.Fatalf("harness = %q", out)
	}
	// Go must also reject frame keys containing U+FFFD (produced when encoding/json
	// decodes lone UTF-16 surrogates such as \ud800 / \udc00) so forged JSON cannot
	// collapse two distinct JS surrogate keys onto one Go epoch/origin key.
	raw := `[{"__kankanPage":{"href":"https://top.example/watch","epoch":1,"document":"doc","frameRevision":1},` +
		`"__kankanFrameEpochs":{"f\ud800":1,"f\udc00":2,"f\ufffd":3,"ok":4},` +
		`"__kankanFrameOrigins":{"f\ud800":"https://a.example","f\udc00":"https://b.example","ok":"https://ok.example"}}]`
	drain := ParseSnifferDrain(raw)
	if len(drain.FrameEpochs) != 1 || drain.FrameEpochs["ok"] != 4 {
		t.Fatalf("FrameEpochs = %+v, want only ok=4", drain.FrameEpochs)
	}
	if len(drain.VerifiedFrameOrigins) != 1 || drain.VerifiedFrameOrigins["ok"] != "https://ok.example" {
		t.Fatalf("VerifiedFrameOrigins = %+v, want only ok", drain.VerifiedFrameOrigins)
	}
}

// TestSecFixWave6XiaohongshuNoteConfirms pins Wave-6 BY #2 part B: a note object
// that explicitly names the route ID is episode evidence, so its stream is
// confirmed instead of staying provisional forever.
func TestSecFixWave6XiaohongshuNoteConfirms(t *testing.T) {
	raw := runSecHardeningHarness(t, "xiaohongshu-confirmed")
	streams := ParseSniffedJSON(raw, "https://www.xiaohongshu.com/explore/noteB", "", "")
	if len(streams) != 1 || streams[0].URL != "https://sns-video-b.xhscdn.com/noteB" || !streams[0].confirmed {
		t.Fatalf("xiaohongshu capture = %+v (drain %s)", streams, raw)
	}
}

// TestSecFixWave6XiaohongshuLateNoteID pins Wave-6 W6-4C P2-3: a note drained
// without an explicit ID publishes provisionally; when note.noteId later names
// the route on the same retained object, the memoized payload must be rescanned
// and the capture confirmed.
func TestSecFixWave6XiaohongshuLateNoteID(t *testing.T) {
	const page = "https://www.xiaohongshu.com/explore/noteB"
	const target = "https://sns-video-b.xhscdn.com/noteB"
	raw := runSecHardeningHarness(t, "xiaohongshu-note-id-late")
	streams := ParseSniffedJSON(raw, page, "", "")
	if len(streams) != 1 || streams[0].URL != target || !streams[0].confirmed {
		t.Fatalf("late note ID capture = %+v (drain %s)", streams, raw)
	}
}

// TestSecFixWave6XiaohongshuMismatchedNoteID pins Wave-6 W6-4C P2-4: when the
// retained entry later names a different note, its provisional stream is
// retracted through the bounded rejection walk instead of being skipped.
func TestSecFixWave6XiaohongshuMismatchedNoteID(t *testing.T) {
	const page = "https://www.xiaohongshu.com/explore/noteB"
	const target = "https://sns-video-a.xhscdn.com/noteA.mp4"
	raw := runSecHardeningHarness(t, "xiaohongshu-note-id-mismatch")
	streams := ParseSniffedJSON(raw, page, "", "")
	if len(streams) != 1 || streams[0].URL != target || !streams[0].suppressed || !streams[0].episodeMismatch {
		t.Fatalf("mismatched note retraction = %+v (drain %s)", streams, raw)
	}
}

// TestSecFixWave6XiaohongshuConfirmedNoteContradicted retracts a previously
// confirmed stream when the exact same retained note entry later mutates to a
// different note ID while keeping that URL. Both the preload and Go's
// StreamCollector must retire the previously confirmed stream.
func TestSecFixWave6XiaohongshuConfirmedNoteContradicted(t *testing.T) {
	for _, scenario := range []string{
		"xiaohongshu-confirmed-note-id-mismatch",
		"xiaohongshu-list-note-id-mismatch",
		"xiaohongshu-bounded-confirmation-owners",
	} {
		t.Run(scenario, func(t *testing.T) {
			assertXiaohongshuConfirmationRetracted(t, scenario)
		})
	}
}

func assertXiaohongshuConfirmationRetracted(t *testing.T, scenario string) {
	t.Helper()
	const page = "https://www.xiaohongshu.com/explore/noteB"
	const target = "https://sns-video-a.xhscdn.com/noteA.mp4"
	out := runSecHardeningHarness(t, scenario)
	var pair struct {
		First  string `json:"first"`
		Second string `json:"second"`
	}
	if err := json.Unmarshal([]byte(out), &pair); err != nil {
		t.Fatalf("unmarshal harness output: %v (%s)", err, out)
	}
	collector := NewStreamCollector()
	firstStreams := ParseSniffedJSON(pair.First, page, "", "")
	if len(firstStreams) != 1 || firstStreams[0].URL != target || !firstStreams[0].confirmed {
		t.Fatalf("first drain = %+v, want confirmed %s", firstStreams, target)
	}
	for _, s := range firstStreams {
		collector.Add(s)
	}
	if got := collector.List(); len(got) != 1 || got[0].URL != target {
		t.Fatalf("collector after first drain = %+v", got)
	}
	secondStreams := ParseSniffedJSON(pair.Second, page, "", "")
	if len(secondStreams) != 1 || secondStreams[0].URL != target ||
		!secondStreams[0].suppressed || !secondStreams[0].episodeMismatch || !secondStreams[0].episodeStale {
		t.Fatalf("second drain = %+v, want stale episode-mismatch suppression", secondStreams)
	}
	for _, s := range secondStreams {
		collector.Add(s)
	}
	if got := collector.List(); len(got) != 0 {
		t.Fatalf("collector retained contradicted confirmed stream: %+v", got)
	}
}

// TestSecFixWave6XiaohongshuSuppressionSurvives pins Wave-6 BY #2 part A: a
// site.suppressed retraction from the xiaohongshu extractor was dropped by the
// Go allowlist, so a retained note's stream could never be retired.
func TestSecFixWave6XiaohongshuSuppressionSurvives(t *testing.T) {
	const page = "https://www.xiaohongshu.com/explore/noteB"
	const target = "https://sns-video-a.xhscdn.com/noteA.mp4"
	raw := `[{"url":"` + target + `","mime":"video/mp4","source":"site.suppressed","episodeMismatch":true,"href":"` + page + `","top":true,"epoch":1,"at":1},` +
		`{"__kankanPage":{"href":"` + page + `","epoch":1,"document":"doc","frameRevision":1}}]`
	streams := ParseSniffedJSON(raw, page, "", "")
	if len(streams) != 1 || streams[0].URL != target || !streams[0].suppressed || !streams[0].episodeMismatch {
		t.Fatalf("xiaohongshu suppression = %+v", streams)
	}
}

// TestSecFix18MetadataHostParity pins RedTeam-18 P2: the browser sniffer's metadata name list
// was missing the bare "metadata" alias and the AWS EC2-internal name that other packages in
// this app already refuse, and the Alibaba CGNAT and AWS IPv6 endpoints had to keep
// classifying as non-public on their own.
func TestSecFix18MetadataHostParity(t *testing.T) {
	// The metadata name list covers every alias the rest of the app refuses by name.
	for _, name := range []string{
		"metadata",
		"metadata.",
		"METADATA",
		"instance-data.ec2.internal",
		"Instance-Data.EC2.Internal.",
		"metadata.google.internal",
		"metadata.goog",
		"metadata.azure.internal",
		"instance-data",
	} {
		if got, ok := hostTierOf(&url.URL{Host: name}); !ok || got != tierLinkLocal {
			t.Errorf("hostTierOf(%q) = %v, %v, want tierLinkLocal, true", name, got, ok)
		}
	}
	// And a public page cannot point playback at any of them.
	const page = "https://video.example/watch"
	for _, target := range []string{
		"http://metadata/x.m3u8",
		"http://instance-data.ec2.internal/latest/meta-data/x.m3u8",
		"http://100.100.100.200/latest/meta-data/x.m3u8", // Alibaba Cloud metadata
		"http://[fd00:ec2::254]/latest/meta-data/x.m3u8", // AWS IMDS over IPv6
		"http://[fd00:0ec2:0:0::254]/x.m3u8",
	} {
		if SniffTargetAllowed(page, target) {
			t.Errorf("public page capture of %q was allowed", target)
		}
		if streams := ParseSniffedJSON(`[{"url":"`+target+`","mime":"application/vnd.apple.mpegurl"}]`, page, "", ""); len(streams) != 0 {
			t.Errorf("public page kept metadata stream %q: %+v", target, streams)
		}
	}
	// The literal addresses classify as their own ranges, not merely as a public address.
	for _, tc := range []struct {
		host string
		want hostTier
	}{
		{"100.100.100.200", tierLinkLocal},      // Alibaba Cloud metadata
		{"100.100.100.199", tierPrivate},        // CGNAT 100.64.0.0/10
		{"[fd00:ec2::254]", tierLinkLocal},      // AWS IPv6 metadata
		{"[64:ff9b::6464:64c8]", tierLinkLocal}, // NAT64 of 100.100.100.200
		{"[2002:6464:64c8::]", tierLinkLocal},   // 6to4 of 100.100.100.200
		{"239.255.0.1", tierLinkLocal},          // IPv4 multicast
		{"[ff02::1]", tierLinkLocal},            // IPv6 multicast
		{"[ff05::1:3]", tierLinkLocal},
	} {
		if got, ok := hostTierOf(&url.URL{Host: tc.host}); !ok || got != tc.want {
			t.Errorf("hostTierOf(%q) = %v, %v, want %v, true", tc.host, got, ok, tc.want)
		}
	}
	// Addresses outside the restricted ranges remain reachable from a public page.
	for _, target := range []string{"http://100.128.0.1/live.m3u8", "https://cdn.example/live.m3u8"} {
		if !SniffTargetAllowed(page, target) {
			t.Errorf("public page capture of %q was blocked", target)
		}
	}
}

func TestPreloadAncestorOriginsSiblingSubdomainAndOpaque(t *testing.T) {
	raw := runSecHardeningHarness(t, "ancestor-origins")
	streams := ParseSniffedJSON(raw, "https://top.example.com/watch", "", "")
	byURL := make(map[string]SniffedStream, len(streams))
	for _, s := range streams {
		byURL[s.URL] = s
	}
	// 1. Sibling subdomain chain (top.example.com -> mid.example.com -> leaf.example.com):
	//    mid.location throws SecurityError, so preload uses location.ancestorOrigins
	//    and keeps the context same-site (opaque=false)!
	sibling, ok := byURL["https://cdn.example.com/sibling.m3u8"]
	if !ok {
		t.Fatalf("missing sibling capture in %s", raw)
	}
	if _, _, opaque := sibling.CookieContext(); opaque {
		t.Fatalf("sibling subdomain chain was wrongly marked opaque (drain=%s)", raw)
	}
	// 2. Cross-site intermediate (A -> B -> A) MUST be opaque.
	aba, ok := byURL["https://cdn.example.com/aba.m3u8"]
	if !ok {
		t.Fatalf("missing A->B->A capture in %s", raw)
	}
	if _, _, opaque := aba.CookieContext(); !opaque {
		t.Fatalf("A -> B -> A chain was not marked opaque (drain=%s)", raw)
	}
	// 3. Opaque ("null") intermediate MUST be opaque.
	op, ok := byURL["https://cdn.example.com/opaque.m3u8"]
	if !ok {
		t.Fatalf("missing opaque-ancestor capture in %s", raw)
	}
	if _, _, opaque := op.CookieContext(); !opaque {
		t.Fatalf("opaque intermediate ancestor was not marked opaque (drain=%s)", raw)
	}
	// 4. Missing ancestorOrigins on a cross-origin intermediate MUST fail closed
	//    to opaque even when document.referrer looks same-site.
	noAnc, ok := byURL["https://cdn.example.com/no-ancestors.m3u8"]
	if !ok {
		t.Fatalf("missing no-ancestors capture in %s", raw)
	}
	if _, _, opaque := noAnc.CookieContext(); !opaque {
		t.Fatalf("missing ancestorOrigins with same-site document.referrer was wrongly treated as same-site (drain=%s)", raw)
	}
	// 5. Page-forged location.ancestorOrigins defined after preload when no native
	//    getter was present MUST be ignored and marked opaque.
	forged, ok := byURL["https://cdn.example.com/forged-ancestors.m3u8"]
	if !ok {
		t.Fatalf("missing forged-ancestors capture in %s", raw)
	}
	if _, _, opaque := forged.CookieContext(); !opaque {
		t.Fatalf("page-forged ancestorOrigins was wrongly treated as same-site (drain=%s)", raw)
	}
}
