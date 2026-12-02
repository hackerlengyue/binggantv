package browser

import (
	"encoding/json"
	"os/exec"
	"testing"
)

// Wave-4 Lane O1J: the ninth review pass over the sniffer's bounded retirement queue.
//
// Two retirements could still be lost. A queue overflow silently dropped the oldest pending
// retirement, and when its frame record had also been evicted from the live frame table no
// later record named that registration, so Go kept the stale capture forever. A drain that
// carried only retirements (no new captures) allocated no batch ID either, so Go never
// acknowledged it and the oldest retirement for a reused frame ID stayed queued forever,
// hiding every later retirement of that frame.
//
// The preload now arms a full retirement sync on overflow (a sentinel entry in the metadata
// payload telling Go that the accompanying table is the complete set of live registrations)
// and allocates a batch ID for any drain that carries retirements or a sync.

// TestWave4LaneO1JOverflowArmsFullRetireSync drives the real preload in node: a delivered
// iframe capture's retirement is pushed out of the bounded queue while its frame record is
// evicted from the live table, and one further registration stays live. The next drain must
// carry an untrimmed full-sync marker, and RetireFrameEpochs must retire exactly the omitted
// registration while the live capture survives. Acknowledging the sync must clear it.
func TestWave4LaneO1JOverflowArmsFullRetireSync(t *testing.T) {
	node := mustNode(t)
	bridge := NewSnifferBridge()
	preloadPath := writeTemp(t, "preload.js", bridge.PreloadScript())
	harnessPath := writeTemp(t, "laneO1j-retiresync.cjs", laneO1JRetireSyncHarnessJS)
	out, err := exec.Command(node, harnessPath, preloadPath, bridge.Secret()).Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && len(exitErr.Stderr) > 0 {
			t.Fatalf("full-sync harness failed: %v\n%s", err, exitErr.Stderr)
		}
		t.Fatalf("full-sync harness failed: %v", err)
	}
	var payloads struct {
		First   string `json:"first"`
		Sync    string `json:"sync"`
		Settled string `json:"settled"`
	}
	if err := json.Unmarshal(out, &payloads); err != nil {
		t.Fatalf("harness printed %q, which is not JSON: %v", out, err)
	}

	const page = "https://video.example/watch"
	const oldURL = "https://cdn.example/old.m3u8"
	const liveURL = "https://cdn.example/live.m3u8"
	first := ParseSnifferDrain(payloads.First)
	sync := ParseSnifferDrain(payloads.Sync)
	settled := ParseSnifferDrain(payloads.Settled)

	if first.BatchID == "" || sync.BatchID == "" || sync.BatchID == first.BatchID {
		t.Fatalf("drain batch markers: first %q sync %q, want two distinct acknowledged batches",
			first.BatchID, sync.BatchID)
	}
	if _, ok := sync.FrameEpochs[frameRetireSyncKey]; !ok {
		t.Fatalf("the overflow drain carried no full-sync sentinel: %v", sync.FrameEpochs)
	}
	if _, ok := sync.FrameEpochs["frameOld"]; ok {
		t.Fatal("frameOld kept a plain epoch entry, want the registration-scoped live table only")
	}
	if reg, _ := laneO1JFrameEpoch(sync.FrameEpochs, "frameOld"); reg != 0 {
		t.Fatal("frameOld's evicted registration reappeared in the live frame table")
	}
	if reg, _ := laneO1JFrameEpoch(sync.FrameEpochs, "frameLive"); reg == 0 {
		t.Fatal("the live registration is missing from the full-sync table")
	}

	var oldStream, liveStream SniffedStream
	for _, stream := range first.Streams(page, "", "") {
		if stream.URL == oldURL {
			oldStream = stream
		}
	}
	for _, stream := range sync.Streams(page, "", "") {
		if stream.URL == liveURL {
			liveStream = stream
		}
	}
	if oldStream.URL == "" || oldStream.frame != "frameOld" || oldStream.frameReg == 0 {
		t.Fatalf("first drain did not deliver frameOld's capture: %+v", oldStream)
	}
	if liveStream.URL == "" || liveStream.frame != "frameLive" || liveStream.frameReg == 0 {
		t.Fatalf("sync drain did not deliver frameLive's capture: %+v", liveStream)
	}
	c := NewStreamCollector()
	if !c.Add(oldStream) || !c.Add(liveStream) {
		t.Fatal("collector dropped a capture it must hold before the sync")
	}

	if !c.RetireFrameEpochs(sync.FrameEpochs) {
		t.Fatal("the full-sync table did not retire the dropped registration's capture")
	}
	got := c.List()
	if len(got) != 1 || got[0].URL != liveURL || got[0].frame != "frameLive" {
		t.Fatalf("collector after the full sync = %+v, want only the live registration's capture", got)
	}

	// The acknowledged sync has reconciled the host, so it must not repeat: the next drain
	// carries no sentinel and no batch, and the unchanged-page revision stays put.
	if _, ok := settled.FrameEpochs[frameRetireSyncKey]; ok {
		t.Fatal("the acknowledged full sync was delivered again")
	}
	if settled.BatchID != "" {
		t.Fatalf("an idle drain after the acknowledged sync kept batch %q", settled.BatchID)
	}
	if settled.Page.FrameRevision != sync.Page.FrameRevision {
		t.Fatalf("an unchanged drain after the acknowledged sync moved FrameRevision %d -> %d",
			sync.Page.FrameRevision, settled.Page.FrameRevision)
	}
}

// TestWave4LaneO1JRetirementOnlyDrainsAreAcknowledged drives the real preload in node: one
// frame ID is evicted and re-registered, so both registrations retire with zero new captures.
// The first retirement-only drain must still allocate a batch ID, and acknowledging it must
// clear that retirement so the next drain delivers the second registration's retirement with a
// strictly newer frame revision and its own batch ID. Acknowledging that one settles the queue.
func TestWave4LaneO1JRetirementOnlyDrainsAreAcknowledged(t *testing.T) {
	node := mustNode(t)
	bridge := NewSnifferBridge()
	preloadPath := writeTemp(t, "preload.js", bridge.PreloadScript())
	harnessPath := writeTemp(t, "laneO1j-retireonly.cjs", laneO1JRetirementOnlyHarnessJS)
	out, err := exec.Command(node, harnessPath, preloadPath, bridge.Secret()).Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && len(exitErr.Stderr) > 0 {
			t.Fatalf("retirement-only harness failed: %v\n%s", err, exitErr.Stderr)
		}
		t.Fatalf("retirement-only harness failed: %v", err)
	}
	var payloads struct {
		First  string `json:"first"`
		Second string `json:"second"`
		Third  string `json:"third"`
	}
	if err := json.Unmarshal(out, &payloads); err != nil {
		t.Fatalf("harness printed %q, which is not JSON: %v", out, err)
	}

	first := ParseSnifferDrain(payloads.First)
	second := ParseSnifferDrain(payloads.Second)
	third := ParseSnifferDrain(payloads.Third)

	if first.BatchID == "" {
		t.Fatal("a retirement-only drain allocated no batch ID, so the host could never acknowledge it")
	}
	if second.BatchID == "" || second.BatchID == first.BatchID {
		t.Fatalf("second drain batch = %q, want a new acknowledged batch (first %q)", second.BatchID, first.BatchID)
	}
	if third.BatchID != "" {
		t.Fatalf("the settled idle drain kept batch %q", third.BatchID)
	}
	if second.Page.FrameRevision <= first.Page.FrameRevision {
		t.Fatalf("second FrameRevision = %d, want strictly newer than %d so the host dispatches it",
			second.Page.FrameRevision, first.Page.FrameRevision)
	}
	if third.Page.FrameRevision != second.Page.FrameRevision {
		t.Fatalf("an unchanged drain moved FrameRevision %d -> %d",
			second.Page.FrameRevision, third.Page.FrameRevision)
	}

	firstReg, firstEpoch := laneO1JFrameEpoch(first.FrameEpochs, "dup")
	secondReg, secondEpoch := laneO1JFrameEpoch(second.FrameEpochs, "dup")
	if firstEpoch != 2 || secondEpoch != 2 {
		t.Fatalf("retirement epochs = %d / %d, want the advanced epoch 2 for both registrations",
			firstEpoch, secondEpoch)
	}
	if firstReg == 0 || secondReg == 0 || secondReg == firstReg {
		t.Fatalf("registration tokens = %d / %d, want the acknowledged first retirement replaced by the second registration",
			firstReg, secondReg)
	}
	// The frame ID is still live under its second registration, so the settled drain must keep
	// exactly that live owner identity.
	thirdReg, thirdEpoch := laneO1JFrameEpoch(third.FrameEpochs, "dup")
	if thirdReg != secondReg || thirdEpoch != secondEpoch {
		t.Fatalf("settled live owner = %d/%d, want the live second registration %d/%d",
			thirdReg, thirdEpoch, secondReg, secondEpoch)
	}
	for name, epochs := range map[string]map[string]uint64{
		"first": first.FrameEpochs, "second": second.FrameEpochs, "third": third.FrameEpochs,
	} {
		if _, ok := epochs[frameRetireSyncKey]; ok {
			t.Fatalf("%s drain carried a full-sync sentinel without a queue overflow", name)
		}
	}
}

// TestWave4LaneO1JFullSyncKeepsTopFrameAndUntaggedCaptures pins the full-sync boundaries: a
// table omission proves only that a registration-tagged capture's registration ended. The top
// document's captures and an untagged observation carry no registration, and a live
// registration keeps its capture even when other registrations of the same frame ID vanished.
func TestWave4LaneO1JFullSyncKeepsTopFrameAndUntaggedCaptures(t *testing.T) {
	const base = "https://cdn.example/"
	c := NewStreamCollector()
	top := SniffedStream{URL: base + "top.m3u8", Format: "hls", Kind: StreamPrimary, topFrame: true, frameEpoch: 1}
	untagged := SniffedStream{URL: base + "untagged.m3u8", Format: "hls", Kind: StreamPrimary, frameEpoch: 1}
	live := SniffedStream{URL: base + "live.m3u8", Format: "hls", Kind: StreamPrimary, frame: "frameLive", frameReg: 7, frameEpoch: 1}
	reused := SniffedStream{URL: base + "reused.m3u8", Format: "hls", Kind: StreamPrimary, frame: "frameLive", frameReg: 3, frameEpoch: 1}
	evicted := SniffedStream{URL: base + "evicted.m3u8", Format: "hls", Kind: StreamPrimary, frame: "frameOld", frameReg: 5, frameEpoch: 1}
	stale := SniffedStream{URL: base + "stale.m3u8", Format: "hls", Kind: StreamPrimary, frame: "frameLive", frameReg: 7, frameEpoch: 0}
	for _, stream := range []SniffedStream{top, untagged, live, reused, evicted, stale} {
		if !c.Add(stream) {
			t.Fatalf("collector dropped %s", stream.URL)
		}
	}
	c.blocked = map[streamCaptureKey]struct{}{
		captureKey(base+"top.m3u8", top):         {},
		captureKey(base+"evicted.m3u8", evicted): {},
	}

	epochs := map[string]uint64{
		frameRetireSyncKey:             1,
		frameEpochKey("frameLive", 7):  1,
		frameEpochKey("frameOther", 9): 2,
	}
	if !c.RetireFrameEpochs(epochs) {
		t.Fatal("the full-sync table did not retire the omitted registration's capture")
	}
	got := map[string]bool{}
	for _, stream := range c.List() {
		got[stream.URL] = true
	}
	for _, keep := range []string{top.URL, untagged.URL, live.URL} {
		if !got[keep] {
			t.Errorf("full sync retired %s, which has no missing registration", keep)
		}
	}
	for _, drop := range []string{reused.URL, evicted.URL, stale.URL} {
		if got[drop] {
			t.Errorf("full sync kept %s, whose registration the complete table omits or orders behind", drop)
		}
	}
	if _, ok := c.blocked[captureKey(base+"top.m3u8", top)]; !ok {
		t.Error("full sync removed a top-frame suppression key")
	}
	if _, ok := c.blocked[captureKey(base+"evicted.m3u8", evicted)]; ok {
		t.Error("full sync kept the evicted registration's suppression key")
	}
}

// laneO1JFrameEpoch finds the registration token and epoch a payload reports for one frame ID.
func laneO1JFrameEpoch(epochs map[string]uint64, frame string) (uint64, uint64) {
	for key, epoch := range epochs {
		if name, reg, registered := splitFrameEpochKey(key); registered && name == frame {
			return reg, epoch
		}
	}
	return 0, 0
}

// laneO1JPageHarnessJS is the vm scaffold shared by both ninth-review harnesses.
const laneO1JPageHarnessJS = `"use strict";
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

function makeTop() {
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
  return { top, send };
}
`

// laneO1JRetireSyncHarnessJS delivers one capture, retires its registration, then overflows
// both the frame table and the retirement queue so only a full sync can reconcile the host.
const laneO1JRetireSyncHarnessJS = laneO1JPageHarnessJS + `
const { top, send } = makeTop();
const oldURL = "https://cdn.example/old.m3u8";
const liveURL = "https://cdn.example/live.m3u8";

// The capture the collector will hold, delivered while the frame table is still small.
send("frameOld", oldURL, "https://old.example", 1);
const first = bridgeCall(top.context, "drain", false, true, "", "");
const firstAck = batchIDOf(first);
assert.match(firstAck, /^kb-/, "the first drain did not keep a batch");

// Retire frameOld after its capture was delivered.
send("frameOld", null, "https://old.example", 2);

// 135 registrations advance past their first epoch. That pushes 136 retirements through the
// 128-entry queue (dropping frameOld's) and evicts frameOld's record from the frame table.
for (let i = 0; i < 135; i++) {
  const frame = "flood-" + i;
  const origin = "https://flood" + i + ".example";
  send(frame, null, origin, 1);
  send(frame, null, origin, 2);
}

// A registration created after the flood stays live and delivers a capture.
send("frameLive", liveURL, "https://live.example", 1);

const sync = bridgeCall(top.context, "drain", false, true, firstAck, "");
const syncPage = pageOf(sync);
assert.ok(syncPage, "the overflow drain lost its page record");
assert.equal(syncPage.__kankanRetireSync, true, "the queue overflow did not arm a full retirement sync");
assert.ok(!syncPage.__kankanFrameEpochs || !Object.prototype.hasOwnProperty.call(syncPage.__kankanFrameEpochs, "frameOld"),
  "frameOld was not evicted from the live frame table");
assert.ok(syncPage.__kankanFrameEpochs && Object.prototype.hasOwnProperty.call(syncPage.__kankanFrameEpochs, "frameLive"),
  "the live registration is missing from the full-sync table");
const syncBatch = batchIDOf(sync);
assert.match(syncBatch, /^kb-/, "the sync drain did not keep an ackable batch");

// The acknowledged sync passes: the host reconciled the omitted registration, so the next
// drain carries no marker and keeps the frame revision put.
const settled = bridgeCall(top.context, "drain", false, true, syncBatch, "");
const settledPage = pageOf(settled);
assert.ok(settledPage, "the settled drain lost its page record");
assert.ok(!settledPage.__kankanRetireSync, "the acknowledged full sync was repeated");
assert.equal(settledPage.__kankanPage.frameRevision, syncPage.__kankanPage.frameRevision,
  "an unchanged drain after the acknowledged sync moved the frame revision");

process.stdout.write(JSON.stringify({ first: first, sync: sync, settled: settled }));
`

// laneO1JRetirementOnlyHarnessJS reuses one frame ID across two registrations that both retire
// with zero new captures, so every drain is a retirement-only envelope.
const laneO1JRetirementOnlyHarnessJS = laneO1JPageHarnessJS + `
const { top, send } = makeTop();

// The first registration of the frame ID advances and queues its retirement.
send("dup", null, "https://dup.example", 1);
send("dup", null, "https://dup.example", 2);

// 129 registrations evict the first dup record from the 128-record frame table.
for (let i = 0; i < 129; i++) {
  send("evict-" + i, null, "https://evict" + i + ".example", 1);
}

// The reused frame ID registers anew and advances again: its second retirement queues behind
// the first, and no drain ever carried a capture.
send("dup", null, "https://dup.example", 1);
send("dup", null, "https://dup.example", 2);

const first = bridgeCall(top.context, "drain", false, true, "", "");
const firstPage = pageOf(first);
const firstBatch = batchIDOf(first);
assert.match(firstBatch, /^kb-/, "a retirement-only drain allocated no batch ID");
assert.equal(firstPage.__kankanFrameEpochs.dup, 2, "the first drain lost the retirement epoch");
const firstReg = firstPage.__kankanFrameRegs.dup;
assert.ok(firstReg > 0, "the first drain lost the retirement registration");

const second = bridgeCall(top.context, "drain", false, true, firstBatch, "");
const secondPage = pageOf(second);
const secondBatch = batchIDOf(second);
assert.match(secondBatch, /^kb-/, "the second retirement-only drain allocated no batch ID");
assert.notEqual(secondBatch, firstBatch, "the second drain reused the acknowledged batch ID");
assert.ok(secondPage.__kankanPage.frameRevision > firstPage.__kankanPage.frameRevision,
  "the second retirement did not present a strictly newer frame revision");
assert.equal(secondPage.__kankanFrameEpochs.dup, 2, "the second drain lost the later retirement epoch");
const secondReg = secondPage.__kankanFrameRegs.dup;
assert.ok(secondReg > firstReg, "the acknowledged retirement hid the later registration's retirement");

const third = bridgeCall(top.context, "drain", false, true, secondBatch, "");
const thirdPage = pageOf(third);
assert.equal(batchIDOf(third), "", "a settled drain allocated a batch ID");
assert.equal(thirdPage.__kankanPage.frameRevision, secondPage.__kankanPage.frameRevision,
  "an unchanged settled drain moved the frame revision");
assert.equal(thirdPage.__kankanFrameRegs.dup, secondReg,
  "the settled drain lost the frame's live registration");
assert.ok(!thirdPage.__kankanRetireSync, "a settled drain carried a full-sync sentinel");

process.stdout.write(JSON.stringify({ first: first, second: second, third: third }));
`
