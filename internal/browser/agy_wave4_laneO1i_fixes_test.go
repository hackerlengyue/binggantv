package browser

import (
	"encoding/json"
	"os/exec"
	"testing"
)

// Wave-4 Lane O1I: the eighth review pass over the sniffer's trimmed-retry retirement path.
//
// A trim under size pressure omits a frame's retirement epoch, and frame-table eviction then
// removes the frame record that was the only other carrier of that epoch before the next
// complete drain. drainPage advanced FrameRevision as before, but the evicted registration no
// longer appeared in the frame table, so Go never received the retirement and its collector
// kept the stale capture forever. The preload now remembers each unacknowledged retirement in
// pendingRetirements, merges it into every page record, and clears it only when an
// acknowledged envelope actually transmitted it after trimming.

// TestWave4LaneO1IEvictedFrameRetirementStillDeliveredAfterTrimmedRetry drives the real preload
// in node: an iframe capture is delivered to the collector, its registration advances, a trimmed
// retry omits that epoch while the frame table grows past its cap and evicts the registration,
// and the next drain must still carry the retirement so RetireFrameEpochs removes the stale
// stream. A further acknowledged drain must then clear it without moving FrameRevision.
func TestWave4LaneO1IEvictedFrameRetirementStillDeliveredAfterTrimmedRetry(t *testing.T) {
	node := mustNode(t)
	bridge := NewSnifferBridge()
	preloadPath := writeTemp(t, "preload.js", bridge.PreloadScript())
	harnessPath := writeTemp(t, "laneO1i-frameeviction.cjs", laneO1IFrameEvictionHarnessJS)
	out, err := exec.Command(node, harnessPath, preloadPath, bridge.Secret()).Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && len(exitErr.Stderr) > 0 {
			t.Fatalf("frame eviction harness failed: %v\n%s", err, exitErr.Stderr)
		}
		t.Fatalf("frame eviction harness failed: %v", err)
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
	if trimmed.BatchID == "" || restored.BatchID == "" || idle.BatchID != "" {
		t.Fatalf("drain batch markers: trimmed %q restored %q idle %q, want a retried batch, a new batch, and none",
			trimmed.BatchID, restored.BatchID, idle.BatchID)
	}
	if _, ok := laneO1HFrameEpoch(trimmed.FrameEpochs, "frameX"); ok {
		t.Fatal("the trimmed retry still carried frameX's epoch; the envelope was not trimmed")
	}
	// The frame table holds at most MAX_ITEMS live records, and the flood evicted frameX from
	// it. A restored table that still carries frameX with more entries than that cap can only
	// have come from the pending retirement, not from the live frame record.
	if len(restored.FrameEpochs) <= maxLiveFrameRecords {
		t.Fatalf("restored FrameEpochs = %d entries, want more than the %d-record live cap",
			len(restored.FrameEpochs), maxLiveFrameRecords)
	}
	restoredEpoch, ok := laneO1HFrameEpoch(restored.FrameEpochs, "frameX")
	if !ok || restoredEpoch != 2 {
		t.Fatalf("restored frameX epoch = %d (present=%t), want the evicted registration's 2",
			restoredEpoch, ok)
	}
	if restored.Page.FrameRevision <= trimmed.Page.FrameRevision {
		t.Fatalf("restored FrameRevision = %d, want strictly newer than the trimmed retry's %d",
			restored.Page.FrameRevision, trimmed.Page.FrameRevision)
	}
	if restored.Page.FrameRevision <= first.Page.FrameRevision {
		t.Fatalf("restored FrameRevision = %d, want strictly newer than the first drain's %d",
			restored.Page.FrameRevision, first.Page.FrameRevision)
	}
	if !c.RetireFrameEpochs(restored.FrameEpochs) {
		t.Fatal("the restored frame epochs did not retire the evicted registration's stream")
	}
	if got := c.List(); len(got) != 0 {
		t.Fatalf("retired iframe stream survived the restored epochs: %+v", got)
	}

	// The restored drain's batch is acknowledged next. Its envelope actually transmitted the
	// retirement, so pendingRetirements must clear, an idle drain must not repeat the epoch,
	// and the fast path's revision must stay put.
	if idle.Page.FrameRevision != restored.Page.FrameRevision {
		t.Fatalf("an unchanged idle drain moved FrameRevision %d -> %d",
			restored.Page.FrameRevision, idle.Page.FrameRevision)
	}
	if _, ok := laneO1HFrameEpoch(idle.FrameEpochs, "frameX"); ok {
		t.Fatal("the acknowledged retirement stayed pending after its ack")
	}
	if len(idle.FrameEpochs) != maxLiveFrameRecords {
		t.Fatalf("idle FrameEpochs = %d entries, want the %d live records only",
			len(idle.FrameEpochs), maxLiveFrameRecords)
	}
}

// maxLiveFrameRecords mirrors the preload's MAX_ITEMS frame-table budget for the harness
// assertions above.
const maxLiveFrameRecords = 128

// laneO1IFrameEvictionHarnessJS runs the preload in a vm and reproduces the eviction sequence: a
// batch is kept while the page record is small, the iframe that owns a delivered capture advances
// its epoch, and enough new registrations both trim the retry's page record and evict the iframe
// from the live frame table before any complete drain can carry its epoch. It prints the first
// delivery, the trimmed retry, the next complete drain and one further idle drain.
const laneO1IFrameEvictionHarnessJS = `"use strict";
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

// Fill a batch whose body nearly reaches the envelope cap. The frame table now holds frameX
// and longframe.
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
// retirement epoch must reach the host even though the pending batch no longer carries it.
send("frameX", null, retiredOrigin, 2);

// 129 registrations exceed the 128-record frame table, evicting the oldest record -- frameX --
// before any complete drain can carry its retirement epoch. The long 96-byte frame IDs also
// grow the retry's page record far past its remaining budget.
for (let i = 0; i < 127; i++) {
  const head = "frame-" + i + "-";
  send(head + "x".repeat(96 - head.length), null, "https://flood.example", 1);
}

const trimmed = bridgeCall(top.context, "pending");
assert.equal(batchIDOf(trimmed), ack, "the retried payload lost the batch marker");
const trimmedPage = pageOf(trimmed);
assert.ok(trimmedPage, "the trimmed retry lost its page record");
assert.ok(!trimmedPage.__kankanFrameEpochs || !Object.prototype.hasOwnProperty.call(trimmedPage.__kankanFrameEpochs, "frameX"),
  "the retry was not trimmed: it still carries the omittable frame epoch");

// Acknowledge the retry whose page record omitted frameX's epoch. The frame record has been
// evicted, so only the pending retirement can still deliver that epoch.
const restored = bridgeCall(top.context, "drain", false, true, ack, "");
const restoredPage = pageOf(restored);
assert.ok(restoredPage, "the restoring drain lost its page record");
assert.ok(restoredPage.__kankanFrameEpochs && restoredPage.__kankanFrameEpochs.frameX === 2,
  "the restoring drain did not carry the evicted registration's retirement epoch");
assert.equal(restoredPage.__kankanFrameRegs && restoredPage.__kankanFrameRegs.frameX, 1,
  "the restoring drain did not pair the retirement with its registration");
assert.ok(Object.keys(restoredPage.__kankanFrameEpochs).length > 128,
  "frameX was not evicted: the merged table must exceed the live frame-table cap");
const restoredBatch = batchIDOf(restored);
assert.match(restoredBatch, /^kb-/, "the restoring drain did not keep the next batch");
assert.notEqual(restoredBatch, ack, "the restoring drain reused the acknowledged batch ID");

// Acknowledge the restoring drain: the retirement has now actually reached the host, so the
// next idle drain must drop it and keep the same frame revision.
const idle = bridgeCall(top.context, "drain", false, true, restoredBatch, "");
const idlePage = pageOf(idle);
assert.ok(idlePage, "the idle drain lost its page record");
assert.equal(idlePage.__kankanPage.frameRevision, restoredPage.__kankanPage.frameRevision,
  "an unchanged idle drain moved the frame revision");
assert.ok(!idlePage.__kankanFrameEpochs || !Object.prototype.hasOwnProperty.call(idlePage.__kankanFrameEpochs, "frameX"),
  "the acknowledged retirement stayed pending after its ack");
assert.equal(Object.keys(idlePage.__kankanFrameEpochs).length, 128,
  "the idle drain did not settle back to the live frame table");

process.stdout.write(JSON.stringify({ first: first, trimmed: trimmed, restored: restored, idle: idle }));
`
