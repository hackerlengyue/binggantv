package browser

import (
	"os/exec"
	"strings"
	"testing"
)

// Wave-4 Lane O1C: review follow-ups for the sniffer's playback-context provenance.
//
//  1. A verified capture that replaces an unverified one must replace its companion track too,
//     including clearing it when the verified capture carries none: the earlier audio was never
//     validated by any browser-reported origin.
//  2. Two verified captures of one frame route that report different origins must never mix
//     context fields: the second capture's Referer, omitReferer and refPolicy cannot replace the
//     first one's while its frameOrigin and AudioURL stay selected.
//  3. A frame ID evicted and re-registered under a different origin must not retroactively
//     authorize a capture retained from the earlier registration. The top window now binds the
//     browser-reported origin and a registration token to every capture it accepts.
//  4. An untagged capture (top:false, no frame) is not a top-frame capture: it must not promote
//     itself over a verified iframe or drop the LAN companion that iframe's scope validated.

// TestWave4LaneO1CVerifiedUpgradeClearsUnverifiedAudio reproduces the first review sequence: an
// unverified capture carries public companion audio, then the verified observation of the same
// frame route arrives with no companion at all. The unverified audio must not survive the
// provenance upgrade.
func TestWave4LaneO1CVerifiedUpgradeClearsUnverifiedAudio(t *testing.T) {
	const page = "https://video.example/watch"
	const video = "https://cdn.example/video.m3u8"
	const publicAudio = "https://cdn.example/audio.m4s"
	unverifiedPayload := `[{"url":"` + video + `","mime":"application/vnd.apple.mpegurl","audioURL":"` + publicAudio + `","frame":"f1","epoch":1,"href":"http://192.168.1.20/player"},` +
		`{"__kankanPage":{"href":"https://video.example/watch","epoch":1,"document":"doc"}}]`
	verifiedPayload := `[{"url":"` + video + `","mime":"application/vnd.apple.mpegurl","frame":"f1","epoch":1,"href":"http://192.168.1.20/player"},` +
		`{"__kankanPage":{"href":"https://video.example/watch","epoch":1,"document":"doc"},"__kankanFrameOrigins":{"f1":"http://192.168.1.20"}}]`

	unverified := ParseSniffedJSON(unverifiedPayload, page, "", "")
	if len(unverified) != 1 || unverified[0].AudioURL != publicAudio || !unverified[0].unverifiedFrame {
		t.Fatalf("unverified capture = %+v, want the public companion of an unverified frame", unverified)
	}
	verified := ParseSniffedJSON(verifiedPayload, page, "", "")
	if len(verified) != 1 || verified[0].AudioURL != "" || verified[0].unverifiedFrame {
		t.Fatalf("verified capture = %+v, want the verified scope without a companion", verified)
	}

	c := NewStreamCollector()
	if !c.Add(unverified[0]) {
		t.Fatal("collector dropped the unverified capture")
	}
	if !c.Add(verified[0]) {
		t.Fatal("collector did not merge the verification upgrade")
	}
	stored := c.List()
	if len(stored) != 1 {
		t.Fatalf("collector holds %d streams, want 1", len(stored))
	}
	if stored[0].AudioURL != "" {
		t.Errorf("verification upgrade retained unverified audio %q, want cleared", stored[0].AudioURL)
	}
	if stored[0].frameOrigin != "http://192.168.1.20" || stored[0].unverifiedFrame {
		t.Fatalf("verification upgrade did not adopt the verified scope: %+v", stored[0])
	}
	if _, audio := stored[0].PlaybackContext(); audio != "" {
		t.Errorf("PlaybackContext audio = %q, want no companion after the upgrade", audio)
	}
}

// TestWave4LaneO1CDifferentVerifiedOriginsNeverMixContext reproduces the second review sequence:
// two verified captures of the same URL, frame and epoch report different origins. The second one
// must not replace the first one's Referer, omitReferer or refPolicy while its AudioURL and
// frameOrigin stay selected -- that would replay one origin's audio under another's context.
func TestWave4LaneO1CDifferentVerifiedOriginsNeverMixContext(t *testing.T) {
	const page = "http://192.168.1.10/ui"
	const video = "https://cdn.example/video.m3u8"
	const lanAudio = "http://192.168.1.30/audio.m4s"
	firstPayload := `[{"url":"` + video + `","mime":"application/vnd.apple.mpegurl","audioURL":"` + lanAudio + `","frame":"f1","epoch":1,"href":"http://192.168.1.20/player"},` +
		`{"__kankanPage":{"href":"http://192.168.1.10/ui","epoch":1,"document":"doc"},"__kankanFrameOrigins":{"f1":"http://192.168.1.20"}}]`
	secondPayload := func(refPolicy, audio string) string {
		policy, companion := "", ""
		if refPolicy != "" {
			policy = `,"refPolicy":"` + refPolicy + `"`
		}
		if audio != "" {
			companion = `,"audioURL":"` + audio + `"`
		}
		return `[{"url":"` + video + `","mime":"application/vnd.apple.mpegurl","frame":"f1","epoch":1,"href":"http://192.168.1.99/player"` + policy + companion + `},` +
			`{"__kankanPage":{"href":"http://192.168.1.10/ui","epoch":1,"document":"doc"},"__kankanFrameOrigins":{"f1":"http://192.168.1.99"}}]`
	}

	for _, tc := range []struct {
		name        string
		refPolicy   string
		secondAudio string
	}{
		{"origin referer", "", ""},
		{"omit referer", "no-referrer", ""},
		// The second origin's own validated companion must stay out too: it belongs to a
		// different registration than the audio field it would replace.
		{"second companion rejected", "", "http://192.168.1.31/other.m4s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := ParseSniffedJSON(firstPayload, page, "", "")
			second := ParseSniffedJSON(secondPayload(tc.refPolicy, tc.secondAudio), page, "", "")
			if len(first) != 1 || len(second) != 1 {
				t.Fatalf("captures = %+v / %+v, want one each", first, second)
			}
			if second[0].frameOrigin != "http://192.168.1.99" {
				t.Fatalf("second capture scope = %q, want its own verified origin", second[0].frameOrigin)
			}
			if second[0].AudioURL != tc.secondAudio {
				t.Fatalf("second capture companion = %q, want its own %q", second[0].AudioURL, tc.secondAudio)
			}

			c := NewStreamCollector()
			if !c.Add(first[0]) {
				t.Fatal("collector dropped the first verified capture")
			}
			if c.Add(second[0]) {
				t.Error("collector mixed a second verified origin into the first capture's context")
			}
			stored := c.List()
			if len(stored) != 1 {
				t.Fatalf("collector holds %d streams, want 1", len(stored))
			}
			if stored[0].frameOrigin != "http://192.168.1.20" || stored[0].unverifiedFrame {
				t.Fatalf("frame scope changed: %+v", stored[0])
			}
			if stored[0].Referer != "http://192.168.1.20/" {
				t.Errorf("Referer = %q, want the first verified origin", stored[0].Referer)
			}
			if stored[0].omitReferer || stored[0].refPolicy != "" {
				t.Errorf("referrer policy changed: omit=%t policy=%q", stored[0].omitReferer, stored[0].refPolicy)
			}
			if stored[0].AudioURL != lanAudio {
				t.Errorf("companion audio = %q, want the first capture's validated %q", stored[0].AudioURL, lanAudio)
			}
			referer, audio := stored[0].PlaybackContext()
			if referer != "http://192.168.1.20/" || audio != lanAudio {
				t.Errorf("PlaybackContext = %q, %q, want the first capture's context", referer, audio)
			}
		})
	}
}

// TestWave4LaneO1CFrameReRegistrationCannotAuthorizeRetainedCapture covers the drain-resolution
// half of the eviction finding: a retained capture from the earlier registration keeps the origin
// bound at receipt, so the current per-frame map entry (the later registration) cannot lend it the
// later origin's LAN reach. The same payload without per-capture binding keeps the legacy
// map-based behavior.
func TestWave4LaneO1CFrameReRegistrationCannotAuthorizeRetainedCapture(t *testing.T) {
	const page = "http://192.168.1.10/ui"
	record := `{"__kankanPage":{"href":"http://192.168.1.10/ui","epoch":1,"document":"doc"},"__kankanFrameEpochs":{"f1":1},"__kankanFrameOrigins":{"f1":"http://192.168.1.20"}}`
	oldBound := `{"url":"http://192.168.1.30/old.m3u8","mime":"application/vnd.apple.mpegurl","frame":"f1","epoch":1,"frameOrigin":"https://evil.example","frameReg":1,"href":"https://evil.example/player"}`
	newBound := `{"url":"http://192.168.1.30/new.m3u8","mime":"application/vnd.apple.mpegurl","frame":"f1","epoch":1,"frameOrigin":"http://192.168.1.20","frameReg":2,"href":"http://192.168.1.20/player"}`

	drain := ParseSnifferDrain(`[` + oldBound + `,` + newBound + `,` + record + `]`)
	if drain.VerifiedFrameOrigins["f1"] != "http://192.168.1.20" {
		t.Fatalf("fixture page record = %+v, want the later registration's origin", drain.VerifiedFrameOrigins)
	}
	var oldItem, newItem sniffedItem
	for _, item := range drain.items {
		switch item.URL {
		case "http://192.168.1.30/old.m3u8":
			oldItem = item
		case "http://192.168.1.30/new.m3u8":
			newItem = item
		}
	}
	if oldItem.FrameOrigin == nil || *oldItem.FrameOrigin != "https://evil.example" || oldItem.FrameReg != 1 {
		t.Fatalf("retained capture binding = %v/%d, want the earlier registration", oldItem.FrameOrigin, oldItem.FrameReg)
	}
	if newItem.FrameOrigin == nil || *newItem.FrameOrigin != "http://192.168.1.20" || newItem.FrameReg != 2 {
		t.Fatalf("later capture binding = %v/%d, want its own registration", newItem.FrameOrigin, newItem.FrameReg)
	}
	if origin, recorded := drain.capturedFrameOrigin(oldItem); !recorded || origin != "https://evil.example" {
		t.Errorf("retained capture resolved to %q (recorded=%t), want its bound origin", origin, recorded)
	}
	if drain.frameHrefVouched(oldItem, "http://192.168.1.20/player", page) {
		t.Error("retained capture vouched for the later registration's frame address")
	}

	streams := drain.streams(page, "", "", true)
	if len(streams) != 1 || streams[0].URL != "http://192.168.1.30/new.m3u8" {
		t.Fatalf("streams = %+v, want only the later registration's LAN capture", streams)
	}
	if streams[0].frameOrigin != "http://192.168.1.20" {
		t.Errorf("new capture scope = %q, want its bound origin", streams[0].frameOrigin)
	}

	// Legacy payloads that only carry the per-frame map keep working exactly as before.
	legacyOld := `{"url":"http://192.168.1.30/old.m3u8","mime":"application/vnd.apple.mpegurl","frame":"f1","epoch":1,"href":"http://192.168.1.20/player"}`
	legacy := ParseSnifferDrain(`[`+legacyOld+`,`+record+`]`).streams(page, "", "", true)
	if len(legacy) != 1 || legacy[0].frameOrigin != "http://192.168.1.20" {
		t.Fatalf("legacy map-only capture = %+v, want the map origin", legacy)
	}

	// An explicitly bound empty origin (opaque or sandboxed frame) must stay unverified: the
	// current map entry for the same frame ID may not stand in for it.
	opaqueBound := `{"url":"http://192.168.1.30/opaque.m3u8","mime":"application/vnd.apple.mpegurl","frame":"f1","epoch":1,"frameOrigin":"","frameReg":3,"href":"http://192.168.1.20/player"}`
	opaqueDrain := ParseSnifferDrain(`[` + opaqueBound + `,` + record + `]`)
	opaque := opaqueDrain.streams(page, "", "", true)
	if len(opaque) != 0 {
		t.Fatalf("opaque bound capture borrowed the map origin: %+v", opaque)
	}
	if origin, recorded := opaqueDrain.capturedFrameOrigin(opaqueDrain.items[0]); !recorded || origin != "" {
		t.Errorf("opaque binding resolved to %q (recorded=%t), want a bound empty origin", origin, recorded)
	}
}

// TestWave4LaneO1CUntaggedCaptureCannotPromoteIframe covers the top-promotion finding: a capture
// with neither "top" nor a frame ID is an opaque observation. It must not replace a verified
// iframe's scope, drop its LAN companion, or, even when its classification is stronger, overwrite
// that provenance as a frame change. A genuine top-frame capture still promotes.
func TestWave4LaneO1CUntaggedCaptureCannotPromoteIframe(t *testing.T) {
	const page = "http://192.168.1.10/ui"
	const video = "https://cdn.example/video.m3u8"
	const lanAudio = "http://192.168.1.30/audio.m4s"
	verifiedPayload := `[{"url":"` + video + `","mime":"application/vnd.apple.mpegurl","audioURL":"` + lanAudio + `","frame":"f1","epoch":1,"href":"http://192.168.1.20/player"},` +
		`{"__kankanPage":{"href":"http://192.168.1.10/ui","epoch":1,"document":"doc"},"__kankanFrameOrigins":{"f1":"http://192.168.1.20"}}]`
	untaggedPayload := `[{"url":"` + video + `","mime":"application/vnd.apple.mpegurl","audioURL":"` + lanAudio + `","epoch":1,"href":"http://192.168.1.20/player"},` +
		`{"__kankanPage":{"href":"http://192.168.1.10/ui","epoch":1,"document":"doc"},"__kankanFrameOrigins":{"f1":"http://192.168.1.20"}}]`

	verified := ParseSniffedJSON(verifiedPayload, page, "", "")
	untagged := ParseSniffedJSON(untaggedPayload, page, "", "")
	if len(verified) != 1 || len(untagged) != 1 {
		t.Fatalf("captures = %+v / %+v, want one each", verified, untagged)
	}
	if untagged[0].topFrame || untagged[0].frame != "" || !untagged[0].unverifiedFrame {
		t.Fatalf("untagged capture = %+v, want an opaque non-top observation", untagged[0])
	}

	c := NewStreamCollector()
	if !c.Add(verified[0]) {
		t.Fatal("collector dropped the verified iframe capture")
	}
	if c.Add(untagged[0]) {
		t.Error("collector changed on an untagged capture, want a no-op merge")
	}
	stored := c.List()
	if len(stored) != 1 {
		t.Fatalf("collector holds %d streams, want 1", len(stored))
	}
	if stored[0].frameOrigin != "http://192.168.1.20" || stored[0].unverifiedFrame || stored[0].topFrame {
		t.Fatalf("untagged capture replaced the verified provenance: %+v", stored[0])
	}
	if stored[0].AudioURL != lanAudio {
		t.Errorf("companion audio = %q, want the verified LAN companion %q", stored[0].AudioURL, lanAudio)
	}
	if referer, audio := stored[0].PlaybackContext(); referer != "http://192.168.1.20/" || audio != lanAudio {
		t.Errorf("PlaybackContext = %q, %q, want the verified iframe context", referer, audio)
	}

	// A stronger untagged classification must not trigger a frame change either: the stream's
	// classification may improve, but the verified scope and its companion stay selected.
	const opaque = "https://cdn.example/play?id=1"
	backupPayload := `[{"url":"` + opaque + `","mime":"video/mp2t","audioURL":"` + lanAudio + `","frame":"f1","epoch":1,"href":"http://192.168.1.20/player"},` +
		`{"__kankanPage":{"href":"http://192.168.1.10/ui","epoch":1,"document":"doc"},"__kankanFrameOrigins":{"f1":"http://192.168.1.20"}}]`
	strongerUntagged := `[{"url":"` + opaque + `","mime":"application/vnd.apple.mpegurl","epoch":1,"href":"http://192.168.1.20/player"},` +
		`{"__kankanPage":{"href":"http://192.168.1.10/ui","epoch":1,"document":"doc"},"__kankanFrameOrigins":{"f1":"http://192.168.1.20"}}]`
	backup := ParseSniffedJSON(backupPayload, page, "", "")
	strong := ParseSniffedJSON(strongerUntagged, page, "", "")
	if len(backup) != 1 || backup[0].Kind != StreamBackup || backup[0].AudioURL != lanAudio {
		t.Fatalf("verified backup capture = %+v, want a backup with the LAN companion", backup)
	}
	if len(strong) != 1 || strong[0].Kind != StreamPrimary || !strong[0].unverifiedFrame {
		t.Fatalf("stronger untagged capture = %+v, want a primary opaque observation", strong)
	}

	c2 := NewStreamCollector()
	if !c2.Add(backup[0]) {
		t.Fatal("collector dropped the verified backup capture")
	}
	c2.Add(strong[0])
	upgraded := c2.List()
	if len(upgraded) != 1 || upgraded[0].Kind != StreamPrimary {
		t.Fatalf("classification upgrade was lost: %+v", upgraded)
	}
	if upgraded[0].frameOrigin != "http://192.168.1.20" || upgraded[0].unverifiedFrame {
		t.Fatalf("stronger untagged capture replaced the verified provenance: %+v", upgraded[0])
	}
	if upgraded[0].AudioURL != lanAudio {
		t.Errorf("stronger untagged capture dropped the LAN companion: %+v", upgraded[0])
	}
	if referer, audio := upgraded[0].PlaybackContext(); referer != "http://192.168.1.20/" || audio != lanAudio {
		t.Errorf("PlaybackContext = %q, %q, want the verified iframe context", referer, audio)
	}

	// A genuine top-frame capture still takes ownership of the stream.
	topPayload := `[{"url":"` + video + `","mime":"application/vnd.apple.mpegurl","audioURL":"` + lanAudio + `","top":true,"epoch":1},` +
		`{"__kankanPage":{"href":"http://192.168.1.10/ui","epoch":1,"document":"doc"}}]`
	top := ParseSniffedJSON(topPayload, page, "", "")
	if len(top) != 1 || !top[0].topFrame {
		t.Fatalf("top capture = %+v, want an explicit top-frame classification", top)
	}
	if !c.Add(top[0]) {
		t.Fatal("collector did not promote a genuine top-frame capture")
	}
	promoted := c.List()
	if len(promoted) != 1 || promoted[0].frameOrigin != "http://192.168.1.10" || promoted[0].unverifiedFrame || !promoted[0].topFrame {
		t.Fatalf("top-frame promotion = %+v, want the page's own scope", promoted)
	}
	if referer, audio := promoted[0].PlaybackContext(); referer != "http://192.168.1.10/" || audio != lanAudio {
		t.Errorf("promoted PlaybackContext = %q, %q, want the page Referer and LAN companion", referer, audio)
	}
}

// TestWave4LaneO1CFrameRegistrationBindingSurvivesEviction drives the real preload in node: an
// iframe capture is accepted under one origin, its frame record is evicted by the frameKeys cap,
// and the same frame ID is registered again under a different origin and observes the exact same
// URL and epoch. The two captures must keep distinct history/queue/acknowledgement keys: the
// retained capture keeps the origin, token, companion and policy bound at receipt, and the later
// registration may neither inherit them nor have its own capture suppressed as a duplicate.
func TestWave4LaneO1CFrameRegistrationBindingSurvivesEviction(t *testing.T) {
	node := mustNode(t)
	bridge := NewSnifferBridge()
	preloadPath := writeTemp(t, "preload.js", bridge.PreloadScript())
	harnessPath := writeTemp(t, "laneO1c-eviction.cjs", laneO1CEvictionHarnessJS)
	out, err := exec.Command(node, harnessPath, preloadPath, bridge.Secret()).Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && len(exitErr.Stderr) > 0 {
			t.Fatalf("eviction harness failed: %v\n%s", err, exitErr.Stderr)
		}
		t.Fatalf("eviction harness failed: %v", err)
	}
	raw := strings.TrimSpace(string(out))
	drain := ParseSnifferDrain(raw)

	const sharedURL = "http://192.168.1.30/live.m3u8"
	const publicAudio = "https://cdn.example/audio.m4s"
	var oldOrigin, newOrigin string
	var oldReg, newReg uint64
	var oldAudio, oldPolicy, newAudio, newPolicy string
	for _, item := range drain.items {
		if item.URL != sharedURL {
			continue
		}
		switch {
		case item.FrameOrigin != nil && *item.FrameOrigin == "https://evil.example":
			oldOrigin, oldReg = *item.FrameOrigin, item.FrameReg
			oldAudio, oldPolicy = item.AudioURL, item.RefPolicy
		case item.FrameOrigin != nil && *item.FrameOrigin == "http://192.168.1.20":
			newOrigin, newReg = *item.FrameOrigin, item.FrameReg
			newAudio, newPolicy = item.AudioURL, item.RefPolicy
		}
	}
	if oldOrigin != "https://evil.example" {
		t.Errorf("retained capture origin = %q, want the origin bound at receipt", oldOrigin)
	}
	if newOrigin != "http://192.168.1.20" {
		t.Errorf("re-registered capture origin = %q, want its own origin", newOrigin)
	}
	if oldReg == 0 || newReg == 0 || oldReg == newReg {
		t.Errorf("registration tokens = %d / %d, want distinct non-zero tokens", oldReg, newReg)
	}
	if oldAudio != publicAudio || oldPolicy != "no-referrer" {
		t.Errorf("retained capture companion/policy = %q/%q, want its own bound values", oldAudio, oldPolicy)
	}
	if newAudio != "" || newPolicy != "origin" {
		t.Errorf("re-registered capture companion/policy = %q/%q, want its own empty companion and policy", newAudio, newPolicy)
	}
	if drain.VerifiedFrameOrigins["f1"] != "http://192.168.1.20" {
		t.Fatalf("frame map = %+v, want the later registration's origin", drain.VerifiedFrameOrigins)
	}

	streams := drain.streams("http://192.168.1.10/ui", "", "", true)
	if len(streams) != 1 || streams[0].URL != sharedURL {
		t.Fatalf("streams = %+v, want only the later registration's LAN capture", streams)
	}
	if streams[0].frameOrigin != "http://192.168.1.20" {
		t.Errorf("re-registered capture scope = %q, want its bound origin", streams[0].frameOrigin)
	}
}

// laneO1CEvictionHarnessJS runs the preload in a vm, feeds the top window iframe messages through
// its real message listener, and prints the drain payload. The message template comes from a
// genuine child scan so the nonce and capture shape are the preload's own.
const laneO1CEvictionHarnessJS = `"use strict";
const assert = require("node:assert/strict");
const fs = require("fs");
const vm = require("vm");
const preloadSrc = fs.readFileSync(process.argv[2], "utf8");
const secret = process.argv[3];

function makePage(options) {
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
  context.top = options.top || context;
  if (options.postMessage) { context.postMessage = options.postMessage; }
  context.emit = function (type, event) {
    const fns = listeners[type] || [];
    for (let i = 0; i < fns.length; i++) { fns[i](event); }
  };
  vm.createContext(context);
  vm.runInContext(preloadSrc, context);
  return { context, MessageEvent };
}

function bridgeName(page) {
  return Object.getOwnPropertyNames(page).find(name => /^kb-bridge-[a-f0-9]{32}$/.test(name));
}
function bridgeCall(page, op, a, b, c, d) {
  const fn = page[bridgeName(page)];
  return typeof fn === "function" ? fn(secret, op, a, b, c, d) : "[]";
}

const top = makePage({ href: "http://192.168.1.10/ui", baseURI: "http://192.168.1.10/" });
const posted = [];
const child = makePage({
  href: "https://evil.example/player",
  baseURI: "https://evil.example/player",
  top: top.context,
  postMessage: function (msg) { posted.push(msg); }
});
child.context.document.querySelectorAll = function () {
  return [{ nodeType: 1, tagName: "VIDEO", currentSrc: "https://cdn.example/frame.m3u8", readyState: 1 }];
};
bridgeCall(child.context, "scan", true);
assert.ok(posted.length, "the child frame posted no discovery to template a message from");
const template = JSON.parse(JSON.stringify(posted[posted.length - 1]));

function send(frame, url, origin, epoch, extra) {
  const message = JSON.parse(JSON.stringify(template));
  message.__kankanSniff.frame = frame;
  message.__kankanSniff.epoch = epoch;
  message.__kankanSniff.href = origin + "/player";
  if (extra) {
    for (const key of Object.keys(extra)) {
      if (extra[key] === undefined) { delete message.__kankanSniff[key]; }
      else { message.__kankanSniff[key] = extra[key]; }
    }
  }
  if (url === null) { delete message.__kankanSniff.url; }
  else { message.__kankanSniff.url = url; }
  top.context.emit("message", new top.MessageEvent({
    data: message, source: child.context, isTrusted: true, origin: origin
  }));
}

// Register f1 under a public origin and retain its capture. It names a companion track and a
// referrer policy so a later registration that observes the identical URL can be checked for
// inheriting them.
const sharedURL = "http://192.168.1.30/live.m3u8";
const publicAudio = "https://cdn.example/audio.m4s";
send("f1", sharedURL, "https://evil.example", 1, { audioURL: publicAudio, refPolicy: "no-referrer" });
// The frameKeys cap keeps MAX_ITEMS (=128) records; 128 more registrations evict f1.
for (let i = 0; i < 128; i++) {
  send("frame-" + i, null, "https://frame-" + i + ".example", 1);
}
// The same frame ID appears again under a LAN origin, observing the exact same URL and epoch,
// but with its own (empty) companion and a different referrer policy.
send("f1", sharedURL, "http://192.168.1.20", 1, { audioURL: undefined, refPolicy: "origin" });

const payload = bridgeCall(top.context, "drain", false, true, "", "");
const parsed = JSON.parse(payload);
const drained = parsed.filter(item => item && typeof item.url === "string");
assert.equal(drained.length, 2, "the retained and re-registered captures must both be delivered");
assert.equal(drained[0].frameOrigin, "https://evil.example");
assert.equal(drained[0].audioURL, publicAudio, "the earlier registration keeps its own companion");
assert.equal(drained[0].refPolicy, "no-referrer");
assert.equal(drained[1].frameOrigin, "http://192.168.1.20");
assert.equal(drained[1].audioURL, undefined,
  "the later registration must not inherit the earlier registration's companion");
assert.equal(drained[1].refPolicy, "origin",
  "the later registration must not inherit the earlier registration's referrer policy");
assert.notEqual(drained[0].frameReg, drained[1].frameReg);
const page = parsed.find(item => item && item.__kankanPage);
assert.ok(page && page.__kankanFrameOrigins && page.__kankanFrameOrigins.f1 === "http://192.168.1.20",
  "the drain page record must report the later registration's origin");
process.stdout.write(payload);
`
