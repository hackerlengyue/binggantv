package browser

import (
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// Wave-4 Lane O1F: the fifth review pass over the sniffer's frame ownership.
//
//  1. Frame retirement still crossed registrations: the preload retained-capture filter, the
//     drain's stale-item filter and StreamCollector.RetireFrameEpochs all compared epochs by the
//     frame ID alone. A frame ID reused by a later registration (higher epoch, different token)
//     then retired the previous registration's captures and suppression keys.
//  2. A confirmed capture cleared the selected media.hint flag even when the registration tokens
//     differed, so the collector kept the old registration's context and dropped the confirmed
//     capture's companion audio.
//  3. At the owner cap, replacing an unrelated slot re-ran selection from insertion order; an
//     earlier owner that had since reached the selected owner's priority took over and the
//     selected owner's companion audio disappeared.

// TestWave4LaneO1FRetirementScopedToRegistration drives the drain and collector layers with one
// frame ID reused by two registrations: the earlier registration's capture and its suppression
// key survive the later registration's higher epoch, and both are retired only when the earlier
// registration itself advances.
func TestWave4LaneO1FRetirementScopedToRegistration(t *testing.T) {
	const page = "https://video.example/watch"
	const video = "https://cdn.example/live.m3u8"
	const firstAudio = "https://a.example/a.m4s"
	const secondAudio = "https://b.example/b.m4s"
	pageRecord := `{"__kankanPage":{"href":"https://video.example/watch","epoch":1,"document":"doc"},` +
		`"__kankanFrameEpochs":{"f1":2},"__kankanFrameRegs":{"f1":2},"__kankanFrameOrigins":{"f1":"https://b.example"}}`
	firstItem := `{"url":"` + video + `","mime":"application/vnd.apple.mpegurl","audioURL":"` + firstAudio +
		`","frame":"f1","epoch":1,"frameOrigin":"https://a.example","frameReg":1,"href":"https://a.example/player"}`
	secondItem := `{"url":"` + video + `","mime":"application/vnd.apple.mpegurl","audioURL":"` + secondAudio +
		`","frame":"f1","epoch":2,"frameOrigin":"https://b.example","frameReg":2,"href":"https://b.example/player"}`
	drain := ParseSnifferDrain(`[` + firstItem + `,` + secondItem + `,` + pageRecord + `]`)

	// The page record pairs the epoch with the registration that reported it, so nothing looks
	// like a plain frame-ID epoch any more.
	if got, ok := drain.FrameEpochs[frameEpochKey("f1", 2)]; !ok || got != 2 {
		t.Fatalf("registration-scoped epoch = %d (present=%t), want 2 keyed by f1/reg 2", got, ok)
	}
	if _, ok := drain.FrameEpochs["f1"]; ok {
		t.Fatal("registered frame kept a plain epoch entry, which can order another registration")
	}

	// The later registration's epoch 2 must not filter the earlier registration's epoch 1 item.
	streams := drain.Streams(page, "", "")
	if len(streams) != 2 || streams[0].frameReg != 1 || streams[1].frameReg != 2 {
		t.Fatalf("streams = %+v, want both registrations' captures", streams)
	}

	c := NewStreamCollector()
	for _, stream := range streams {
		c.Add(stream)
	}
	if got := len(c.owners[0]); got != 2 {
		t.Fatalf("owner slots = %d, want one per registration", got)
	}
	if got := c.List()[0]; got.frameReg != 1 || got.frameOrigin != "https://a.example" || got.AudioURL != firstAudio {
		t.Fatalf("selected stream = %+v, want the earlier registration's context", got)
	}

	// A suppression key retained from the earlier registration must survive the later one's
	// epoch advance: it belongs to a route that registration still owns.
	const adURL = "https://cdn.example/ad.m3u8"
	c.Add(SniffedStream{URL: adURL, frame: "f1", frameReg: 1, frameEpoch: 1, suppressed: true})
	if len(c.blocked) != 1 {
		t.Fatalf("suppression keys = %d, want the earlier registration's", len(c.blocked))
	}
	if c.RetireFrameEpochs(drain.FrameEpochs) {
		t.Error("the later registration's epoch changed the collector")
	}
	if len(c.blocked) != 1 {
		t.Fatal("the later registration's epoch removed the earlier registration's suppression key")
	}
	if got := len(c.owners[0]); got != 2 {
		t.Fatalf("owner slots after the later registration retired = %d, want both", got)
	}

	// When the earlier registration itself advances to epoch 2, its capture and suppression key
	// are stale: the same registration now filters the item and retires the collector state.
	advanceRecord := `{"__kankanPage":{"href":"https://video.example/watch","epoch":1,"document":"doc"},` +
		`"__kankanFrameEpochs":{"f1":2},"__kankanFrameRegs":{"f1":1},"__kankanFrameOrigins":{"f1":"https://a.example"}}`
	advance := ParseSnifferDrain(`[` + firstItem + `,` + advanceRecord + `]`)
	if got := advance.Streams(page, "", ""); len(got) != 0 {
		t.Fatalf("streams = %+v, want the earlier registration's stale epoch dropped", got)
	}
	if !c.RetireFrameEpochs(advance.FrameEpochs) {
		t.Fatal("the earlier registration's own epoch advance did not retire its captures")
	}
	if len(c.blocked) != 0 {
		t.Fatal("the earlier registration's own epoch advance kept its suppression key")
	}
	if got := len(c.owners[0]); got != 1 {
		t.Fatalf("owner slots after the earlier registration advanced = %d, want the later one only", got)
	}
	selected := c.List()[0]
	if selected.frameReg != 2 || selected.frameOrigin != "https://b.example" || selected.AudioURL != secondAudio {
		t.Fatalf("selected stream = %+v, want the later registration's context", selected)
	}
}

// TestWave4LaneO1FPreloadRetiresPerRegistration drives the real preload in node: a capture from
// one registration of a frame ID must survive the frame record's eviction and a re-registration
// under a higher epoch, while the same registration's own epoch advance still retires its older
// capture. The drain must report each frame epoch with the registration token it belongs to.
func TestWave4LaneO1FPreloadRetiresPerRegistration(t *testing.T) {
	node := mustNode(t)
	bridge := NewSnifferBridge()
	preloadPath := writeTemp(t, "preload.js", bridge.PreloadScript())
	harnessPath := writeTemp(t, "laneO1f-retirement.cjs", laneO1FRetirementHarnessJS)
	out, err := exec.Command(node, harnessPath, preloadPath, bridge.Secret()).Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && len(exitErr.Stderr) > 0 {
			t.Fatalf("retirement harness failed: %v\n%s", err, exitErr.Stderr)
		}
		t.Fatalf("retirement harness failed: %v", err)
	}
	raw := strings.TrimSpace(string(out))
	drain := ParseSnifferDrain(raw)

	const sharedURL = "https://cdn.example/reused.m3u8"
	var reused []sniffedItem
	for _, item := range drain.items {
		if item.URL == sharedURL {
			reused = append(reused, item)
		}
		if item.URL == "https://cdn.example/same.m3u8" {
			t.Errorf("the same registration's older epoch was still delivered: %+v", item)
		}
	}
	if len(reused) != 2 {
		t.Fatalf("reused frame ID captures = %d, want the earlier and later registrations'", len(reused))
	}
	if reused[0].FrameReg == 0 || reused[1].FrameReg == 0 || reused[0].FrameReg == reused[1].FrameReg {
		t.Fatalf("registration tokens = %d / %d, want distinct non-zero tokens", reused[0].FrameReg, reused[1].FrameReg)
	}
	if reused[0].Epoch != 1 || reused[1].Epoch != 2 {
		t.Fatalf("capture epochs = %d / %d, want 1 / 2", reused[0].Epoch, reused[1].Epoch)
	}
	if got, ok := drain.FrameEpochs[frameEpochKey("fReuse", reused[1].FrameReg)]; !ok || got != 2 {
		t.Fatalf("page record epoch = %d (present=%t), want 2 paired with the later registration", got, ok)
	}
	if _, ok := drain.FrameEpochs["fReuse"]; ok {
		t.Fatal("page record reported a plain frame epoch that can order another registration")
	}

	// The drain's stale filter and the collector's retirement judge each capture inside its own
	// registration, so both survive the later registration's epoch 2.
	streams := drain.Streams("http://192.168.1.10/ui", "", "")
	if len(streams) != 2 || streams[0].frameReg != reused[0].FrameReg || streams[1].frameReg != reused[1].FrameReg {
		t.Fatalf("streams = %+v, want both registrations' captures", streams)
	}
	c := NewStreamCollector()
	for _, stream := range streams {
		c.Add(stream)
	}
	if got := len(c.owners[0]); got != 2 {
		t.Fatalf("owner slots = %d, want one per registration", got)
	}
	if c.RetireFrameEpochs(drain.FrameEpochs) {
		t.Error("the reused frame ID's later epoch changed the collector")
	}
	if got := len(c.owners[0]); got != 2 {
		t.Fatalf("owner slots after retirement = %d, want both registrations kept", got)
	}
}

// TestWave4LaneO1FConfirmedCaptureTakesOverOtherRegistrationsHint reproduces the second review
// sequence: a selected media.hint from one registration of a frame, then a confirmed capture of
// the same URL and frame ID from another registration with its own context and companion audio.
// The hint must not be confirmed in place with the first registration's context; selection must
// move to the confirmed owner.
func TestWave4LaneO1FConfirmedCaptureTakesOverOtherRegistrationsHint(t *testing.T) {
	const pageOrigin = "https://page.example"
	const video = "https://cdn.example/segment.m4s"
	const companion = "https://cdn.example/audio.m4s"
	hint := SniffedStream{
		URL: video, Format: "m4s", Kind: StreamBackup,
		Referer: "https://hint.example/", pageOrigin: pageOrigin,
		frame: "f1", frameReg: 1, frameEpoch: 1, hint: true,
		frameOrigin: "https://hint.example",
	}
	confirmed := SniffedStream{
		URL: video, Format: "m4s", Kind: StreamBackup, AudioURL: companion,
		Referer: "https://confirmed.example/", pageOrigin: pageOrigin,
		frame: "f1", frameReg: 2, frameEpoch: 1,
		frameOrigin: "https://confirmed.example",
	}

	c := NewStreamCollector()
	if !c.Add(hint) {
		t.Fatal("collector dropped the markup hint")
	}
	if got := c.List()[0]; !got.hint || got.frameReg != 1 {
		t.Fatalf("selected hint = %+v, want the first registration's hint", got)
	}
	if !c.Add(confirmed) {
		t.Fatal("collector did not move selection to the confirmed capture")
	}
	stored := c.List()
	if len(stored) != 1 {
		t.Fatalf("collector holds %d streams, want 1", len(stored))
	}
	got := stored[0]
	if got.hint {
		t.Fatalf("confirmed capture of another registration confirmed the hint in place: %+v", got)
	}
	if got.frameReg != 2 || got.frameOrigin != "https://confirmed.example" {
		t.Fatalf("selected provenance = reg %d origin %q, want the confirmed registration's", got.frameReg, got.frameOrigin)
	}
	if got.AudioURL != companion {
		t.Errorf("companion audio = %q, want the confirmed capture's %q", got.AudioURL, companion)
	}
	if referer, audio := got.PlaybackContext(); referer != "https://confirmed.example/" || audio != companion {
		t.Errorf("PlaybackContext = %q, %q, want the confirmed registration's context", referer, audio)
	}
	if len(c.owners[0]) != 2 {
		t.Fatalf("owner slots = %d, want the hint's and the confirmed capture's", len(c.owners[0]))
	}

	// A capture of the hint's own registration still confirms it in place, companion included.
	hintSame := hint
	hintSame.frameReg, hintSame.frameOrigin, hintSame.Referer = 3, "https://same.example", "https://same.example/"
	confirmedSame := confirmed
	confirmedSame.frameReg, confirmedSame.frameOrigin, confirmedSame.Referer = 3, "https://same.example", "https://same.example/"
	c2 := NewStreamCollector()
	c2.Add(hintSame)
	if !c2.Add(confirmedSame) {
		t.Fatal("collector dropped the same registration's confirming capture")
	}
	same := c2.List()[0]
	if same.hint || same.frameReg != 3 || same.AudioURL != companion || same.frameOrigin != "https://same.example" {
		t.Fatalf("same-registration confirmation = %+v, want the hint confirmed with its own companion", same)
	}
}

// TestWave4LaneO1FCapEvictionKeepsSelectedOwner reproduces the third review sequence: an early,
// weaker owner reaches the selected owner's priority, then a capped insertion reuses an unrelated
// unverified owner slot. Selection must stay on the owner that carries the companion audio; the
// earlier equal-priority owner may not take over on a recomputation.
func TestWave4LaneO1FCapEvictionKeepsSelectedOwner(t *testing.T) {
	const pageOrigin = "http://192.168.1.10"
	const video = "https://cdn.example/video.m3u8"
	const companion = "https://cdn.example/audio.m4s"
	const earlierOrigin = "https://earlier.example"
	const selectedOrigin = "https://selected.example"

	owner := func(frame string, reg uint64, kind StreamKind, format, audio, origin string) SniffedStream {
		return SniffedStream{
			URL: video, Kind: kind, Format: format, AudioURL: audio,
			Referer: origin + "/", pageOrigin: pageOrigin,
			frame: frame, frameReg: reg, frameEpoch: 1,
			frameOrigin: origin,
		}
	}

	c := NewStreamCollector()
	if !c.Add(owner("fE", 1, StreamBackup, "ts", "", earlierOrigin)) {
		t.Fatal("collector dropped the earlier owner")
	}
	if !c.Add(owner("fS", 2, StreamPrimary, "hls", companion, selectedOrigin)) {
		t.Fatal("collector dropped the selected owner")
	}
	if got := c.List()[0]; got.frame != "fS" || got.AudioURL != companion {
		t.Fatalf("selected stream = %+v, want the companion-owning capture", got)
	}
	// An unverified slot a capped insertion may reuse without trading away selection.
	c.Add(SniffedStream{
		URL: video, Kind: StreamBackup, Format: "ts", pageOrigin: pageOrigin,
		frame: "fU", frameReg: 3, frameEpoch: 1, unverifiedFrame: true,
	})
	for i := 0; len(c.owners[0]) < maxStreamFrameOwners; i++ {
		c.Add(owner("f"+strconv.Itoa(i), uint64(10+i), StreamBackup, "ts", "", "https://other.example"))
	}
	if got := len(c.owners[0]); got != maxStreamFrameOwners {
		t.Fatalf("owner slots = %d, want the cap %d", got, maxStreamFrameOwners)
	}

	// The earlier owner reaches the selected owner's priority but still carries no companion.
	c.Add(owner("fE", 1, StreamPrimary, "hls", "", earlierOrigin))
	if got := c.List()[0]; got.frame != "fS" || got.AudioURL != companion || got.frameOrigin != selectedOrigin {
		t.Fatalf("earlier owner's priority upgrade changed selection: %+v", got)
	}

	// The 129th owner reuses the unrelated unverified slot. Recomputing selection from insertion
	// order would hand it to the earlier equal-priority owner and drop the companion audio.
	if c.Add(owner("fNew", 99, StreamBackup, "ts", "", "https://new.example")) {
		t.Error("reusing an unrelated owner slot changed the selected stream")
	}
	stored := c.List()
	if len(stored) != 1 {
		t.Fatalf("collector holds %d streams, want 1", len(stored))
	}
	got := stored[0]
	if got.frame != "fS" || got.frameReg != 2 {
		t.Fatalf("selected owner = %q/reg %d, want the companion-owning fS", got.frame, got.frameReg)
	}
	if got.frameOrigin != selectedOrigin || got.AudioURL != companion {
		t.Fatalf("selected context = origin %q audio %q, want the companion-owning owner's", got.frameOrigin, got.AudioURL)
	}
	if referer, audio := got.PlaybackContext(); referer != selectedOrigin+"/" || audio != companion {
		t.Errorf("PlaybackContext = %q, %q, want the selected owner's context", referer, audio)
	}
	var hasEarlier, hasNew, hasUnverified bool
	for _, slot := range c.owners[0] {
		switch slot.frame {
		case "fE":
			hasEarlier = true
		case "fNew":
			hasNew = true
		case "fU":
			hasUnverified = true
		}
	}
	if !hasEarlier || !hasNew || hasUnverified {
		t.Errorf("owner slots: earlier=%t new=%t unverified-still-present=%t, want the unrelated slot reused",
			hasEarlier, hasNew, hasUnverified)
	}
}

// laneO1FRetirementHarnessJS runs the preload in a vm and feeds iframe messages through its real
// message listener. It first advances one registration's epoch (whose older capture must be
// retired), then evicts a frame record and re-registers the same frame ID under a higher epoch
// (whose earlier capture must survive).
const laneO1FRetirementHarnessJS = `"use strict";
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

// One registration advancing its own epoch retires the earlier epoch's capture.
const sameURL = "https://cdn.example/same.m3u8";
send("fSame", sameURL, "https://same.example", 1);
send("fSame", null, "https://same.example", 2);

// A reused frame ID: the earlier registration's capture must survive the later one's epoch.
const sharedURL = "https://cdn.example/reused.m3u8";
const publicAudio = "https://cdn.example/audio.m4s";
send("fReuse", sharedURL, "https://first.example", 1, { audioURL: publicAudio });
// The frameKeys cap keeps 128 records; these registrations evict fReuse entirely.
for (let i = 0; i < 128; i++) { send("frame-" + i, null, "https://frame-" + i + ".example", 1); }
send("fReuse", sharedURL, "http://second.example", 2, { audioURL: undefined });

const payload = bridgeCall(top.context, "drain", false, true, "", "");
const parsed = JSON.parse(payload);
const drained = parsed.filter(item => item && typeof item.url === "string");
assert.equal(drained.filter(item => item.url === sameURL).length, 0,
  "the same registration's older epoch was not retired");
const reused = drained.filter(item => item.url === sharedURL);
assert.equal(reused.length, 2, "the reused frame ID lost the earlier registration's capture");
assert.equal(reused[0].frameOrigin, "https://first.example");
assert.equal(reused[0].epoch, 1);
assert.equal(reused[0].audioURL, publicAudio);
assert.equal(reused[1].frameOrigin, "http://second.example");
assert.equal(reused[1].epoch, 2);
assert.ok(reused[0].frameReg && reused[1].frameReg && reused[0].frameReg !== reused[1].frameReg,
  "the captures must carry their own registration tokens");
const page = parsed.find(item => item && item.__kankanPage);
assert.ok(page, "the drain did not report the page record");
assert.equal(page.__kankanFrameEpochs.fReuse, 2, "the page record lost the current epoch");
assert.equal(page.__kankanFrameRegs.fReuse, reused[1].frameReg,
  "the page record did not pair the epoch with its registration");
process.stdout.write(payload);
`
