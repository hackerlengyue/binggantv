package browser

import (
	"encoding/json"
	"os/exec"
	"testing"
)

// Wave-4 Lane O1H: the seventh review pass over the sniffer's frame-retirement and ownership
// layers.
//
//  1. A retry trimmed under size pressure could omit an iframe's retirement epoch while still
//     advertising the full advanced FrameRevision. Go records that revision, so the next idle
//     drain that restored the epoch carried the same revision, the unchanged-page fast path
//     skipped it, and the retired iframe stream stayed in the collector forever.
//  2. A repeated top-frame markup hint took selection from a confirmed opaque iframe capture.
//     The first arrival merged in place, but the replay hit the existing-owner update path,
//     where ownerSelectionBeats ranked the hint's verified top-frame scope ahead of the
//     capture's confirmation and dropped the capture's companion audio.

// TestWave4LaneO1HTrimmedRetryRestoresFrameRetirement drives the real preload in node. A batch
// is kept while the page record is still small, then the iframe whose capture the collector
// holds advances its epoch and the frame table grows past the retry's remaining budget. The
// trimmed retry cannot carry that epoch, so the next complete drain must advertise a strictly
// newer FrameRevision and the restored epoch must retire the held capture.
func TestWave4LaneO1HTrimmedRetryRestoresFrameRetirement(t *testing.T) {
	node := mustNode(t)
	bridge := NewSnifferBridge()
	preloadPath := writeTemp(t, "preload.js", bridge.PreloadScript())
	harnessPath := writeTemp(t, "laneO1h-framerev.cjs", laneO1HFrameRevisionHarnessJS)
	out, err := exec.Command(node, harnessPath, preloadPath, bridge.Secret()).Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && len(exitErr.Stderr) > 0 {
			t.Fatalf("frame revision harness failed: %v\n%s", err, exitErr.Stderr)
		}
		t.Fatalf("frame revision harness failed: %v", err)
	}
	var payloads struct {
		First    string `json:"first"`
		Trimmed  string `json:"trimmed"`
		Restored string `json:"restored"`
		Idle     string `json:"idle"`
	}
	if err := json.Unmarshal(out, &payloads); err != nil {
		t.Fatalf("harness printed %q, which is not JSON: %v", out, err)
	}

	const page = "https://video.example/watch"
	const retiredURL = "https://cdn.example/retired.m3u8"
	first := ParseSnifferDrain(payloads.First)
	var retired SniffedStream
	for _, stream := range first.Streams(page, "", "") {
		if stream.URL == retiredURL {
			retired = stream
		}
	}
	if retired.URL == "" || retired.frame != "frameX" || retired.frameReg == 0 || retired.frameEpoch != 1 {
		t.Fatalf("first drain did not deliver the iframe capture: %+v", retired)
	}
	c := NewStreamCollector()
	if !c.Add(retired) {
		t.Fatal("collector dropped the iframe capture")
	}

	trimmed := ParseSnifferDrain(payloads.Trimmed)
	restored := ParseSnifferDrain(payloads.Restored)
	idle := ParseSnifferDrain(payloads.Idle)
	if trimmed.BatchID == "" || restored.BatchID == "" {
		t.Fatalf("drains lost their batch markers: trimmed %q restored %q", trimmed.BatchID, restored.BatchID)
	}
	if _, ok := laneO1HFrameEpoch(trimmed.FrameEpochs, "frameX"); ok {
		t.Fatal("the trimmed retry still carried frameX's epoch; the envelope was not trimmed")
	}
	restoredEpoch, ok := laneO1HFrameEpoch(restored.FrameEpochs, "frameX")
	if !ok || restoredEpoch != 2 {
		t.Fatalf("restored frameX epoch = %d (present=%t), want 2", restoredEpoch, ok)
	}
	if restored.Page.FrameRevision <= trimmed.Page.FrameRevision {
		t.Fatalf("restored FrameRevision = %d, want strictly newer than the trimmed retry's %d",
			restored.Page.FrameRevision, trimmed.Page.FrameRevision)
	}
	if idle.Page.FrameRevision != restored.Page.FrameRevision {
		t.Fatalf("an unchanged idle drain moved FrameRevision %d -> %d",
			restored.Page.FrameRevision, idle.Page.FrameRevision)
	}
	if !c.RetireFrameEpochs(restored.FrameEpochs) {
		t.Fatal("the restored frame epochs did not retire the iframe stream")
	}
	if got := c.List(); len(got) != 0 {
		t.Fatalf("retired iframe stream survived the restored epochs: %+v", got)
	}
}

// laneO1HFrameEpoch finds the registration-scoped epoch a payload reports for one frame ID.
func laneO1HFrameEpoch(epochs map[string]uint64, frame string) (uint64, bool) {
	for key, epoch := range epochs {
		if name, _, registered := splitFrameEpochKey(key); registered && name == frame {
			return epoch, true
		}
	}
	return 0, false
}

// TestWave4LaneO1HRepeatedTopHintCannotDisplaceConfirmedIframeCapture reproduces the seventh
// review's ownership sequence: a confirmed opaque iframe capture of an .m4s URL with companion
// audio is selected, then a top-frame markup hint for the same URL arrives and is replayed into
// its existing owner slot. Confirmation outranks a hint on every path, so both arrivals must
// leave the capture and its companion selected.
func TestWave4LaneO1HRepeatedTopHintCannotDisplaceConfirmedIframeCapture(t *testing.T) {
	const page = "https://video.example/watch"
	const video = "https://cdn.example/segment.m4s"
	const companion = "https://cdn.example/audio.m4s"
	pageRecord := `{"__kankanPage":{"href":"https://video.example/watch","epoch":1,"document":"doc"}}`
	// An opaque iframe (no browser-reported origin) capture: source "fetch" keeps it confirmed,
	// and a public companion track survives the unverified scope.
	confirmedPayload := `[{"url":"` + video + `","mime":"video/mp4","audioURL":"` + companion +
		`","frame":"f1","epoch":1,"source":"fetch"},` + pageRecord + `]`
	hintPayload := `[{"url":"` + video + `","mime":"video/mp4","source":"media.hint","top":true,"epoch":1},` +
		pageRecord + `]`

	confirmed := ParseSnifferDrain(confirmedPayload).Streams(page, "", "")
	if len(confirmed) != 1 {
		t.Fatalf("confirmed capture streams = %+v, want one", confirmed)
	}
	if confirmed[0].hint || confirmed[0].verifiedFrameScope() || confirmed[0].AudioURL != companion {
		t.Fatalf("confirmed capture = %+v, want a confirmed opaque capture with its companion", confirmed[0])
	}
	hints := ParseSnifferDrain(hintPayload).Streams(page, "", "")
	if len(hints) != 1 || !hints[0].hint || !hints[0].topFrame || !hints[0].verifiedFrameScope() {
		t.Fatalf("top-frame markup hint = %+v, want a verified hint", hints)
	}

	c := NewStreamCollector()
	if !c.Add(confirmed[0]) {
		t.Fatal("collector dropped the confirmed iframe capture")
	}
	c.Add(hints[0])
	if got := len(c.owners[0]); got != 2 {
		t.Fatalf("owner slots after the first hint = %d, want the capture and the hint", got)
	}
	c.Add(hints[0])

	stored := c.List()
	if len(stored) != 1 {
		t.Fatalf("collector holds %d streams, want 1", len(stored))
	}
	got := stored[0]
	if got.hint || got.topFrame {
		t.Fatalf("repeated markup hint took ownership: %+v", got)
	}
	if got.frame != "f1" || got.frameReg != confirmed[0].frameReg {
		t.Fatalf("selected owner = frame %q reg %d, want the confirmed iframe capture",
			got.frame, got.frameReg)
	}
	if got.AudioURL != companion {
		t.Errorf("companion audio = %q, want the confirmed capture's %q", got.AudioURL, companion)
	}
	if _, audio := got.PlaybackContext(); audio != companion {
		t.Errorf("PlaybackContext companion = %q, want %q", audio, companion)
	}
}

// laneO1HFrameRevisionHarnessJS runs the preload in a vm and reproduces the trimmed-retry
// sequence: a batch is kept while the page record is small, the iframe that owns a delivered
// capture advances its epoch, and 128 frame registrations grow the page record past the
// retry's remaining budget. It prints the first delivery, the trimmed retry, the next complete
// drain and one further idle drain.
const laneO1HFrameRevisionHarnessJS = `"use strict";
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
function pageOf(raw) {
  const parsed = JSON.parse(raw || "[]");
  for (let i = parsed.length - 1; i >= 0; i--) {
    if (parsed[i] && parsed[i].__kankanPage) { return parsed[i]; }
  }
  return null;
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

// The iframe capture the collector will hold, delivered while the page record is still small.
const retiredURL = "https://cdn.example/retired.m3u8";
const retiredOrigin = "https://retired.example";
send("frameX", retiredURL, retiredOrigin, 1);

// Fill a batch whose body nearly reaches the envelope cap.
const longBase = "https://cdn.example/" + "a".repeat(7800) + "/live.m3u8";
for (let i = 0; i < 40; i++) {
  send("longframe", longBase + "?i=" + i, "https://longframe.example", 1);
}

// This drain delivers the capture and keeps a pending batch. Its page record is still small,
// so the retry below has almost no budget left once the frame table grows.
const first = bridgeCall(top.context, "drain", false, true, "", "");
const ack = batchIDOf(first);
assert.match(ack, /^kb-/, "the first drain did not keep a batch");
const firstPage = pageOf(first);
assert.ok(firstPage && firstPage.__kankanPage.frameRevision > 0, "the first drain lost its frame revision");

// The same registration advances its own epoch: its earlier capture is now stale, and its
// retirement epoch must reach the host even though the pending batch does not carry it.
send("frameX", null, retiredOrigin, 2);

// The page record grows far past the retry's remaining budget, so the retry sheds the frame
// epochs it does not carry -- including frameX's retirement epoch.
for (let i = 0; i < 126; i++) {
  const head = "frame-" + i + "-";
  send(head + "x".repeat(96 - head.length), null, "https://flood.example", 1);
}

const trimmed = bridgeCall(top.context, "pending");
assert.equal(batchIDOf(trimmed), ack, "the retried payload lost the batch marker");
const trimmedPage = pageOf(trimmed);
assert.ok(trimmedPage, "the trimmed retry lost its page record");
assert.ok(!trimmedPage.__kankanFrameEpochs || !Object.prototype.hasOwnProperty.call(trimmedPage.__kankanFrameEpochs, "frameX"),
  "the retry was not trimmed: it still carries the omittable frame epoch");

// Acknowledge the batch. The next drain restores the complete frame table.
const restored = bridgeCall(top.context, "drain", false, true, ack, "");
const restoredPage = pageOf(restored);
assert.ok(restoredPage, "the restoring drain lost its page record");
assert.ok(restoredPage.__kankanFrameEpochs && restoredPage.__kankanFrameEpochs.frameX === 2,
  "the restoring drain did not carry frameX's retirement epoch");

// One more idle drain: nothing changed, so the revision must stay put.
const idle = bridgeCall(top.context, "drain", false, true, batchIDOf(restored), "");

process.stdout.write(JSON.stringify({ first: first, trimmed: trimmed, restored: restored, idle: idle }));
`
