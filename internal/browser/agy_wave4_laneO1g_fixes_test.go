package browser

import (
	"os/exec"
	"strings"
	"testing"
)

// Wave-4 Lane O1G: the sixth review pass over the sniffer's delivery and dedup layers.
//
//  1. A pending, unacknowledged batch retains the captures it delivered. If one of their
//     registrations then advances its own epoch, a retry used to resend the retired capture;
//     trimFrames then shed the frame table that would have filtered it, so Go accepted it again.
//  2. Confirming a capture whose own registration already had an owner slot updated that slot
//     but left an earlier hint selected, so the confirmed Referer and companion were lost.
//  3. URL-only deduplication in ParseSniffedJSON kept the first observation regardless of owner:
//     an earlier markup hint swallowed a confirmed capture's Referer, companion and provenance.

// TestWave4LaneO1GPendingRetryDropsRetiredCapture drives the real preload in node: a capture is
// delivered into a pending batch, its frame's own registration then advances its epoch, and the
// batch is retried after the page record's frame table has been trimmed away to fit the envelope.
// The retired capture must not be replayed, and the batch's current captures must survive.
func TestWave4LaneO1GPendingRetryDropsRetiredCapture(t *testing.T) {
	node := mustNode(t)
	bridge := NewSnifferBridge()
	preloadPath := writeTemp(t, "preload.js", bridge.PreloadScript())
	harnessPath := writeTemp(t, "laneO1g-pending.cjs", laneO1GPendingHarnessJS)
	out, err := exec.Command(node, harnessPath, preloadPath, bridge.Secret()).Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && len(exitErr.Stderr) > 0 {
			t.Fatalf("pending harness failed: %v\n%s", err, exitErr.Stderr)
		}
		t.Fatalf("pending harness failed: %v", err)
	}
	raw := strings.TrimSpace(string(out))
	drain := ParseSnifferDrain(raw)
	if drain.BatchID == "" {
		t.Fatal("the retried payload lost its batch marker")
	}
	const page = "https://video.example/watch"
	const retired = "https://cdn.example/retired.m3u8"
	streams := drain.Streams(page, "", "")
	if len(streams) == 0 {
		t.Fatal("the retried batch lost its current captures")
	}
	for _, stream := range streams {
		if stream.URL == retired {
			t.Fatalf("the retry replayed a retired capture: %+v", stream)
		}
	}
}

// TestWave4LaneO1GConfirmationPromotesExistingOwnerSlot reproduces the owner-slot sequence: two
// registrations of one frame ID both hold hints for the same URL with the first selected, then
// the second registration's hint is confirmed with its own companion audio. The confirmed owner
// must become the selected stream so its Referer and companion are not lost.
func TestWave4LaneO1GConfirmationPromotesExistingOwnerSlot(t *testing.T) {
	const pageOrigin = "https://page.example"
	const video = "https://cdn.example/live.m3u8"
	const companion = "https://cdn.example/audio.m4s"
	const hintOrigin = "https://hint.example"
	const confirmedOrigin = "https://confirmed.example"

	hint := func(reg uint64, origin string) SniffedStream {
		return SniffedStream{
			URL: video, Format: "hls", Kind: StreamBackup,
			Referer: origin + "/", pageOrigin: pageOrigin,
			frame: "f1", frameReg: reg, frameEpoch: 1, hint: true,
			frameOrigin: origin,
		}
	}
	confirmed := SniffedStream{
		URL: video, Format: "hls", Kind: StreamPrimary, AudioURL: companion,
		Referer: confirmedOrigin + "/", pageOrigin: pageOrigin,
		frame: "f1", frameReg: 2, frameEpoch: 1,
		frameOrigin: confirmedOrigin,
	}

	c := NewStreamCollector()
	if !c.Add(hint(1, hintOrigin)) {
		t.Fatal("collector dropped the first registration's hint")
	}
	if got := c.List()[0]; !got.hint || got.frameReg != 1 || got.frameOrigin != hintOrigin {
		t.Fatalf("selected hint = %+v, want the first registration's hint", got)
	}
	if c.Add(hint(2, confirmedOrigin)) {
		t.Error("adding the second registration's hint changed the selected stream")
	}
	if got := len(c.owners[0]); got != 2 {
		t.Fatalf("owner slots = %d, want one per registration", got)
	}
	if got := c.List()[0]; !got.hint || got.frameReg != 1 {
		t.Fatalf("selected hint = %+v, want the first registration's hint", got)
	}

	if !c.Add(confirmed) {
		t.Fatal("collector did not promote the confirmed owner")
	}
	stored := c.List()
	if len(stored) != 1 {
		t.Fatalf("collector holds %d streams, want 1", len(stored))
	}
	got := stored[0]
	if got.hint {
		t.Fatalf("confirmation left the earlier hint selected: %+v", got)
	}
	if got.frameReg != 2 || got.frameOrigin != confirmedOrigin {
		t.Fatalf("selected provenance = reg %d origin %q, want the confirmed registration's", got.frameReg, got.frameOrigin)
	}
	if got.AudioURL != companion {
		t.Errorf("companion audio = %q, want the confirmed capture's %q", got.AudioURL, companion)
	}
	if referer, audio := got.PlaybackContext(); referer != confirmedOrigin+"/" || audio != companion {
		t.Errorf("PlaybackContext = %q, %q, want the confirmed registration's context", referer, audio)
	}
}

// TestWave4LaneO1GParseSniffedJSONConfirmedCaptureBeatsEarlierHint feeds ParseSniffedJSON an
// earlier markup hint and a later confirmed capture of another registration whose URL spelling
// normalizes to the same key. The confirmed capture's Referer, companion and provenance must
// survive URL-only deduplication instead of the hint's context standing in for them.
func TestWave4LaneO1GParseSniffedJSONConfirmedCaptureBeatsEarlierHint(t *testing.T) {
	const page = "https://video.example/watch"
	const hintURL = "https://cdn.example/live.m3u8"
	const confirmedURL = "https://CDN.EXAMPLE:443/live.m3u8"
	const companion = "https://cdn.example/audio.m4s"
	const hintOrigin = "https://hint.example"
	const confirmedOrigin = "https://confirmed.example"
	payload := `[` +
		`{"url":"` + hintURL + `","mime":"application/vnd.apple.mpegurl","source":"media.hint",` +
		`"frame":"f1","epoch":1,"frameOrigin":"` + hintOrigin + `","frameReg":1,"href":"` + hintOrigin + `/player"},` +
		`{"url":"` + confirmedURL + `","mime":"application/vnd.apple.mpegurl","source":"media.active",` +
		`"audioURL":"` + companion + `","frame":"f1","epoch":1,"frameOrigin":"` + confirmedOrigin +
		`","frameReg":2,"href":"` + confirmedOrigin + `/player"},` +
		`{"__kankanPage":{"href":"` + page + `","epoch":1,"document":"doc"}}]`

	streams := ParseSniffedJSON(payload, page, "", "")
	if len(streams) != 1 {
		t.Fatalf("streams = %+v, want the equivalent URLs deduplicated into one", streams)
	}
	got := streams[0]
	if got.hint {
		t.Fatalf("the earlier hint stood in for the confirmed capture: %+v", got)
	}
	if got.frameReg != 2 || got.frameOrigin != confirmedOrigin {
		t.Fatalf("selected provenance = reg %d origin %q, want the confirmed registration's", got.frameReg, got.frameOrigin)
	}
	if got.AudioURL != companion {
		t.Errorf("companion audio = %q, want the confirmed capture's %q", got.AudioURL, companion)
	}
	if referer, audio := got.PlaybackContext(); referer != confirmedOrigin+"/" || audio != companion {
		t.Errorf("PlaybackContext = %q, %q, want the confirmed registration's context", referer, audio)
	}

	// A confirmed capture from the hint's own registration is still deduplicated in place by the
	// ordinary merge: the hint is cleared and its registration's context wins.
	sameOwner := `[` +
		`{"url":"` + hintURL + `","mime":"application/vnd.apple.mpegurl","source":"media.hint",` +
		`"frame":"f1","epoch":1,"frameOrigin":"` + confirmedOrigin + `","frameReg":2,"href":"` + confirmedOrigin + `/player"},` +
		`{"url":"` + confirmedURL + `","mime":"application/vnd.apple.mpegurl","source":"media.active",` +
		`"audioURL":"` + companion + `","frame":"f1","epoch":1,"frameOrigin":"` + confirmedOrigin +
		`","frameReg":2,"href":"` + confirmedOrigin + `/player"},` +
		`{"__kankanPage":{"href":"` + page + `","epoch":1,"document":"doc"}}]`
	same := ParseSniffedJSON(sameOwner, page, "", "")
	if len(same) != 1 {
		t.Fatalf("same-owner streams = %+v, want one", same)
	}
	if same[0].hint || same[0].AudioURL != companion || same[0].frameReg != 2 {
		t.Fatalf("same-owner confirmation = %+v, want the hint confirmed in place", same[0])
	}
}

// laneO1GPendingHarnessJS runs the preload in a vm, delivers a batch through the real drain
// handshake, advances one registration's epoch, and prints the unacknowledged batch's retry.
// The batch body is filled to the envelope cap and the frame table is made large enough that
// the retry must shed frame metadata, which is exactly what used to let the retired capture
// through.
const laneO1GPendingHarnessJS = `"use strict";
const assert = require("node:assert/strict");
const fs = require("node:fs");
const vm = require("node:vm");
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
function batchIDOf(raw) {
  const parsed = JSON.parse(raw || "[]");
  const last = parsed.length ? parsed[parsed.length - 1] : null;
  return last && last.__kankanBatch ? last.__kankanBatch : "";
}

const top = makePage({ href: "https://video.example/watch", baseURI: "https://video.example/" });
const posted = [];
const child = makePage({
  href: "https://frame.example/player",
  baseURI: "https://frame.example/player",
  top: top.context,
  postMessage: function (msg) { posted.push(msg); }
});
child.context.document.querySelectorAll = function () {
  return [{ nodeType: 1, tagName: "VIDEO", currentSrc: "https://cdn.example/frame.m3u8", readyState: 1 }];
};
bridgeCall(child.context, "scan", true);
assert.ok(posted.length, "the child frame posted no discovery to template a message from");
const template = JSON.parse(JSON.stringify(posted[posted.length - 1]));

function send(frame, url, origin, epoch) {
  const message = JSON.parse(JSON.stringify(template));
  message.__kankanSniff.frame = frame;
  message.__kankanSniff.epoch = epoch;
  message.__kankanSniff.href = origin + "/player";
  if (url === null) { delete message.__kankanSniff.url; }
  else { message.__kankanSniff.url = url; }
  top.context.emit("message", new top.MessageEvent({
    data: message, source: child.context, isTrusted: true, origin: origin
  }));
}

const retiredURL = "https://cdn.example/retired.m3u8";
const frameOrigin = "https://frame.example";
send("frameA", retiredURL, frameOrigin, 1);

// The frame table holds 128 records; register 126 more (none observes a capture) so the page
// record carries a full epoch/registration table.
for (let i = 0; i < 126; i++) {
  const head = "frame-" + i + "-";
  send(head + "x".repeat(96 - head.length), null, "https://flood.example", 1);
}

// Fill the retained batch with captures whose URLs alone nearly reach the envelope cap, so a
// retry has almost no headroom left for the page record's frame metadata.
const longBase = "https://cdn.example/" + "a".repeat(7800) + "/live.m3u8";
for (let i = 0; i < 40; i++) {
  send("longframe", longBase + "?i=" + i, "https://longframe.example", 1);
}

const first = bridgeCall(top.context, "drain", false, true, "", "");
const ack = batchIDOf(first);
assert.match(ack, /^kb-/, "the drain did not keep a batch");
assert.ok(first.includes(retiredURL), "the first batch did not carry the capture");

// The same registration advances its own epoch: its earlier capture is retired.
send("frameA", null, frameOrigin, 2);

const retried = bridgeCall(top.context, "pending");
assert.equal(batchIDOf(retried), ack, "the retried payload lost the batch marker");
assert.ok(!retried.includes(retiredURL), "the pending retry resent a retired capture");
assert.ok(retried.includes("longframe"), "the retried batch lost its current captures");
process.stdout.write(retried);
`
