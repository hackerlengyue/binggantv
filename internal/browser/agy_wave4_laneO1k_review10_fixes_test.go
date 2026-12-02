package browser

import (
	"encoding/json"
	"os/exec"
	"testing"
)

// Wave-4 Lane O1K: the tenth review pass over the sniffer's full-sync retirement path.
//
// A full sync is the preload's complete statement about live registrations, and the host applies
// it in two steps: RetireFrameEpochs retires every registration-tagged capture the table omits,
// then Streams/Add deliver the envelope's captures. Two holes remained. The drain wrote queued
// retirements into the epoch table before the live frames, so a reused frame ID's older
// retirement shadowed its current registration and the sync retired the live registration's
// captures and suppression keys. And Streams re-emitted a capture of a registration the table
// omitted -- already retired by the first step -- so the following Add resurrected it.

// TestWave4LaneO1KFullSyncLiveTableWinsOverQueuedRetirement drives the real preload in node: a
// frame ID retires, its record is evicted, the ID registers again with a live capture, and the
// retirement queue overflows so the next drain is a full sync. The drain must describe the live
// registration rather than the queued retirement of the same frame ID, so RetireFrameEpochs
// retires the old registration's capture and keeps the live capture and suppression key. The
// acknowledged sync must also clear the queue entry it settled.
func TestWave4LaneO1KFullSyncLiveTableWinsOverQueuedRetirement(t *testing.T) {
	node := mustNode(t)
	bridge := NewSnifferBridge()
	preloadPath := writeTemp(t, "preload.js", bridge.PreloadScript())
	harnessPath := writeTemp(t, "laneO1k-reused-sync.cjs", laneO1KReusedLiveSyncHarnessJS)
	out, err := exec.Command(node, harnessPath, preloadPath, bridge.Secret()).Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && len(exitErr.Stderr) > 0 {
			t.Fatalf("reused-frame sync harness failed: %v\n%s", err, exitErr.Stderr)
		}
		t.Fatalf("reused-frame sync harness failed: %v", err)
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
	const oldURL = "https://cdn.example/reused-old.m3u8"
	const liveURL = "https://cdn.example/reused-live.m3u8"
	first := ParseSnifferDrain(payloads.First)
	syncDrain := ParseSnifferDrain(payloads.Sync)
	settled := ParseSnifferDrain(payloads.Settled)

	if _, ok := syncDrain.FrameEpochs[frameRetireSyncKey]; !ok {
		t.Fatalf("the overflow drain carried no full-sync sentinel: %v", syncDrain.FrameEpochs)
	}
	var oldStream, liveStream SniffedStream
	for _, stream := range first.Streams(page, "", "") {
		if stream.URL == oldURL {
			oldStream = stream
		}
	}
	for _, stream := range syncDrain.Streams(page, "", "") {
		if stream.URL == liveURL {
			liveStream = stream
		}
	}
	if oldStream.URL == "" || oldStream.frame != "reused" || oldStream.frameReg == 0 {
		t.Fatalf("first drain did not deliver the old registration's capture: %+v", oldStream)
	}
	if liveStream.URL == "" || liveStream.frame != "reused" || liveStream.frameReg == 0 ||
		liveStream.frameReg == oldStream.frameReg {
		t.Fatalf("sync drain did not deliver a distinct live registration: %+v", liveStream)
	}

	// The live registration must own the table entry. A queued retirement of the same frame ID
	// is settled by the sync itself and must not shadow the live owner.
	if epoch, ok := syncDrain.FrameEpochs[frameEpochKey("reused", liveStream.frameReg)]; !ok || epoch == 0 {
		t.Fatalf("the full-sync table lost the live registration (frame reused, reg %d): %v",
			liveStream.frameReg, syncDrain.FrameEpochs)
	}
	if _, ok := syncDrain.FrameEpochs[frameEpochKey("reused", oldStream.frameReg)]; ok {
		t.Fatalf("the full-sync table kept the superseded retirement of registration %d: %v",
			oldStream.frameReg, syncDrain.FrameEpochs)
	}

	// Streams must drop the stale capture of the evicted registration; it is retired by omission.
	for _, stream := range syncDrain.Streams(page, "", "") {
		if stream.URL == oldURL {
			t.Fatalf("Streams re-emitted the evicted registration's capture: %+v", stream)
		}
	}

	// Collector semantics: the stale capture and the old suppression key go, the live ones stay.
	c := NewStreamCollector()
	if !c.Add(oldStream) || !c.Add(liveStream) {
		t.Fatal("collector dropped a capture it must hold before the sync")
	}
	blockedURL := "https://cdn.example/reused-live-ad.m3u8"
	liveAd := liveStream
	liveAd.URL = blockedURL
	c.blocked = map[streamCaptureKey]struct{}{captureKey(blockedURL, liveAd): {}}
	if !c.RetireFrameEpochs(syncDrain.FrameEpochs) {
		t.Fatal("the full-sync table did not retire the superseded registration's capture")
	}
	got := c.List()
	if len(got) != 1 || got[0].URL != liveURL || got[0].frameReg != liveStream.frameReg {
		t.Fatalf("collector after the full sync = %+v, want only the live registration's capture", got)
	}
	if _, ok := c.blocked[captureKey(blockedURL, liveAd)]; !ok {
		t.Error("the full sync removed a live registration's suppression key")
	}

	// The acknowledged sync settled the queued retirement, so the next drain must describe the
	// live registration, carry no marker and allocate no batch.
	if _, ok := settled.FrameEpochs[frameRetireSyncKey]; ok {
		t.Fatal("the acknowledged full sync was delivered again")
	}
	if settled.BatchID != "" {
		t.Fatalf("an idle drain after the acknowledged sync kept batch %q", settled.BatchID)
	}
	if _, ok := settled.FrameEpochs[frameEpochKey("reused", oldStream.frameReg)]; ok {
		t.Fatalf("a settled retirement was delivered after the acknowledged sync: %v", settled.FrameEpochs)
	}
	if epoch, ok := settled.FrameEpochs[frameEpochKey("reused", liveStream.frameReg)]; !ok || epoch == 0 {
		t.Fatalf("the settled drain lost the live registration: %v", settled.FrameEpochs)
	}
	if settled.Page.FrameRevision != syncDrain.Page.FrameRevision {
		t.Fatalf("an unchanged drain after the acknowledged sync moved FrameRevision %d -> %d",
			syncDrain.Page.FrameRevision, settled.Page.FrameRevision)
	}
}

// TestWave4LaneO1KFullSyncStreamsDropsEvictedQueuedCapture drives the real preload in node: an
// evicted registration's capture is still queued when a full-sync envelope is built, so the same
// batch carries it beside a live registration's capture. Applying the batch in production order
// -- RetireFrameEpochs, then Streams and Add -- must never put the evicted registration's capture
// back into the collector.
func TestWave4LaneO1KFullSyncStreamsDropsEvictedQueuedCapture(t *testing.T) {
	node := mustNode(t)
	bridge := NewSnifferBridge()
	preloadPath := writeTemp(t, "preload.js", bridge.PreloadScript())
	harnessPath := writeTemp(t, "laneO1k-evicted-capture.cjs", laneO1KEvictedQueuedCaptureHarnessJS)
	out, err := exec.Command(node, harnessPath, preloadPath, bridge.Secret()).Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && len(exitErr.Stderr) > 0 {
			t.Fatalf("evicted-capture sync harness failed: %v\n%s", err, exitErr.Stderr)
		}
		t.Fatalf("evicted-capture sync harness failed: %v", err)
	}
	var payloads struct {
		Sync string `json:"sync"`
	}
	if err := json.Unmarshal(out, &payloads); err != nil {
		t.Fatalf("harness printed %q, which is not JSON: %v", out, err)
	}

	const page = "https://video.example/watch"
	const staleURL = "https://cdn.example/evicted.m3u8"
	const liveURL = "https://cdn.example/live.m3u8"
	syncDrain := ParseSnifferDrain(payloads.Sync)
	if _, ok := syncDrain.FrameEpochs[frameRetireSyncKey]; !ok {
		t.Fatalf("the overflow drain carried no full-sync sentinel: %v", syncDrain.FrameEpochs)
	}
	if _, ok := syncDrain.FrameEpochs[frameEpochKey("gone", 1)]; ok {
		t.Fatalf("the evicted registration is still in the full-sync table: %v", syncDrain.FrameEpochs)
	}

	// The regression precondition: the same envelope really carries the evicted registration's
	// queued capture, tagged with its registration token.
	var staleItem, liveItem *sniffedItem
	for i := range syncDrain.items {
		switch item := &syncDrain.items[i]; item.URL {
		case staleURL:
			staleItem = item
		case liveURL:
			liveItem = item
		}
	}
	if staleItem == nil || staleItem.Frame != "gone" || staleItem.FrameReg == 0 {
		t.Fatalf("the sync envelope no longer carries the evicted registration's queued capture: %+v", staleItem)
	}
	if liveItem == nil || liveItem.Frame != "live" || liveItem.FrameReg == 0 {
		t.Fatalf("the sync envelope no longer carries the live registration's capture: %+v", liveItem)
	}

	// The collector already holds the evicted registration's capture; the sync retires it, and
	// the following Streams/Add pass must not resurrect it. This is the host's exact ordering.
	c := NewStreamCollector()
	if !c.Add(SniffedStream{
		URL: staleURL, Format: "hls", Kind: StreamPrimary,
		frame: staleItem.Frame, frameReg: staleItem.FrameReg, frameEpoch: staleItem.Epoch,
	}) {
		t.Fatal("collector dropped the evicted registration's capture before the sync")
	}
	if !c.RetireFrameEpochs(syncDrain.FrameEpochs) {
		t.Fatal("the full-sync table did not retire the evicted registration's capture")
	}
	for _, stream := range syncDrain.Streams(page, "", "") {
		c.Add(stream)
	}
	got := c.List()
	if len(got) != 1 || got[0].URL != liveURL || got[0].frame != "live" || got[0].frameReg != liveItem.FrameReg {
		t.Fatalf("collector after the production drain order = %+v, want only the live registration's capture", got)
	}
}

// TestWave4LaneO1KStreamsMirrorsFullSyncRetirement pins the Streams boundary without node: a
// full-sync drain drops a registration-tagged capture whose exact owner the table omits, keeps
// one the table names, keeps an epoch-ordered observation out, and never touches top-frame or
// untagged observations -- exactly the set RetireFrameEpochs retires.
func TestWave4LaneO1KStreamsMirrorsFullSyncRetirement(t *testing.T) {
	const page = "https://video.example/watch"
	const evictedURL = "https://cdn.example/evicted.m3u8"
	const liveURL = "https://cdn.example/live.m3u8"
	const untaggedURL = "https://cdn.example/untagged.m3u8"
	const topURL = "https://cdn.example/top.m3u8"
	payload := `[
		{"url":"` + evictedURL + `","frame":"gone","frameReg":3,"epoch":1},
		{"url":"` + liveURL + `","frame":"live","frameReg":9,"epoch":2},
		{"url":"https://cdn.example/stale.m3u8","frame":"live","frameReg":9,"epoch":1},
		{"url":"` + untaggedURL + `","frame":"live","epoch":2},
		{"url":"` + topURL + `","top":true,"epoch":1},
		{"__kankanPage":{"href":"https://video.example/watch","epoch":1,"document":"doc","frameRevision":7},
		 "__kankanFrameEpochs":{"live":2},
		 "__kankanFrameRegs":{"live":9},
		 "__kankanRetireSync":true}
	]`
	drain := ParseSnifferDrain(payload)
	if _, ok := drain.FrameEpochs[frameRetireSyncKey]; !ok {
		t.Fatalf("the payload lost its full-sync sentinel: %v", drain.FrameEpochs)
	}

	streams := drain.Streams(page, "", "")
	got := map[string]SniffedStream{}
	for _, stream := range streams {
		got[stream.URL] = stream
	}
	if _, ok := got[evictedURL]; ok {
		t.Error("Streams kept a capture whose registration the full-sync table omits")
	}
	if _, ok := got["https://cdn.example/stale.m3u8"]; ok {
		t.Error("Streams kept a capture the full-sync table orders behind")
	}
	for _, keep := range []string{liveURL, untaggedURL, topURL} {
		if _, ok := got[keep]; !ok {
			t.Errorf("Streams dropped %s, which the full sync does not retire", keep)
		}
	}

	// The same payload through the host's exact ordering leaves the same set.
	c := NewStreamCollector()
	for _, stream := range []SniffedStream{
		{URL: evictedURL, Format: "hls", Kind: StreamPrimary, frame: "gone", frameReg: 3, frameEpoch: 1},
		{URL: liveURL, Format: "hls", Kind: StreamPrimary, frame: "live", frameReg: 9, frameEpoch: 2},
		{URL: "https://cdn.example/stale.m3u8", Format: "hls", Kind: StreamPrimary, frame: "live", frameReg: 9, frameEpoch: 1},
		{URL: untaggedURL, Format: "hls", Kind: StreamPrimary, frame: "live", frameEpoch: 2},
		{URL: topURL, Format: "hls", Kind: StreamPrimary, topFrame: true, frameEpoch: 1},
	} {
		if !c.Add(stream) {
			t.Fatalf("collector dropped %s before the sync", stream.URL)
		}
	}
	if !c.RetireFrameEpochs(drain.FrameEpochs) {
		t.Fatal("the full-sync table retired nothing")
	}
	for _, stream := range streams {
		c.Add(stream)
	}
	kept := map[string]bool{}
	for _, stream := range c.List() {
		kept[stream.URL] = true
	}
	for _, drop := range []string{evictedURL, "https://cdn.example/stale.m3u8"} {
		if kept[drop] {
			t.Errorf("the production order resurrected %s after the full sync retired it", drop)
		}
	}
	for _, keep := range []string{liveURL, untaggedURL, topURL} {
		if !kept[keep] {
			t.Errorf("the production order lost %s, which the full sync does not retire", keep)
		}
	}
}

// laneO1KReusedLiveSyncHarnessJS retires one registration of a frame ID, evicts its record,
// registers the ID again with a live capture, and overflows the retirement queue so the next
// drain is a full sync carrying the live registration.
const laneO1KReusedLiveSyncHarnessJS = laneO1JPageHarnessJS + `
const { top, send } = makeTop();
const oldURL = "https://cdn.example/reused-old.m3u8";
const liveURL = "https://cdn.example/reused-live.m3u8";

// The first registration delivers a capture, then retires.
send("reused", oldURL, "https://reused.example", 1);
const first = bridgeCall(top.context, "drain", false, true, "", "");
const firstBatch = batchIDOf(first);
assert.match(firstBatch, /^kb-/, "the first drain did not keep a batch");

// 127 other registrations queue retirements ahead of the reused frame's, so the overflow below
// drops one of theirs instead of the reused frame's entry.
for (let i = 0; i < 127; i++) {
  const frame = "fill-" + i;
  const origin = "https://fill" + i + ".example";
  send(frame, null, origin, 1);
  send(frame, null, origin, 2);
}
send("reused", null, "https://reused.example", 2);

// One further retirement overflows the 128-entry queue (arming the full sync), and the
// registration itself evicts the reused frame's record from the 128-entry frame table.
send("fill-127", null, "https://fill127.example", 1);
send("fill-127", null, "https://fill127.example", 2);

// The reused frame ID registers anew and delivers a live capture.
send("reused", liveURL, "https://reused.example", 1);

const sync = bridgeCall(top.context, "drain", false, true, firstBatch, "");
const syncPage = pageOf(sync);
assert.ok(syncPage, "the overflow drain lost its page record");
assert.equal(syncPage.__kankanRetireSync, true, "the queue overflow did not arm a full retirement sync");
assert.ok(syncPage.__kankanFrameEpochs && Object.prototype.hasOwnProperty.call(syncPage.__kankanFrameEpochs, "reused"),
  "the live registration is missing from the full-sync table");
const syncBatch = batchIDOf(sync);
assert.match(syncBatch, /^kb-/, "the sync drain did not keep an ackable batch");

const settled = bridgeCall(top.context, "drain", false, true, syncBatch, "");
const settledPage = pageOf(settled);
assert.ok(settledPage, "the settled drain lost its page record");
assert.ok(!settledPage.__kankanRetireSync, "the acknowledged full sync was repeated");
assert.equal(batchIDOf(settled), "", "the settled drain allocated a batch ID");
assert.equal(settledPage.__kankanPage.frameRevision, syncPage.__kankanPage.frameRevision,
  "an unchanged drain after the acknowledged sync moved the frame revision");

process.stdout.write(JSON.stringify({ first: first, sync: sync, settled: settled }));
`

// laneO1KEvictedQueuedCaptureHarnessJS keeps an evicted registration's capture queued while the
// frame record is evicted and the retirement queue overflows, so the full-sync envelope carries
// both that capture and a live registration's capture.
const laneO1KEvictedQueuedCaptureHarnessJS = laneO1JPageHarnessJS + `
const { top, send } = makeTop();
const staleURL = "https://cdn.example/evicted.m3u8";
const liveURL = "https://cdn.example/live.m3u8";

// The evicted registration's capture stays queued: no drain runs before eviction, and eviction
// queues no retirement of its own.
send("gone", staleURL, "https://gone.example", 1);

// 129 registrations evict "gone" from the frame table, and their retirements overflow the
// 128-entry retirement queue, arming a full sync.
for (let i = 0; i < 129; i++) {
  const frame = "churn-" + i;
  const origin = "https://churn" + i + ".example";
  send(frame, null, origin, 1);
  send(frame, null, origin, 2);
}

// A live registration arrives with its own capture.
send("live", liveURL, "https://live.example", 1);

const sync = bridgeCall(top.context, "drain", false, true, "", "");
const syncPage = pageOf(sync);
assert.ok(syncPage, "the sync drain lost its page record");
assert.equal(syncPage.__kankanRetireSync, true, "the queue overflow did not arm a full retirement sync");
assert.ok(!Object.prototype.hasOwnProperty.call(syncPage.__kankanFrameEpochs, "gone"),
  "the evicted registration is still in the live frame table");
const parsed = JSON.parse(sync);
const staleItem = parsed.find(item => item && item.url === staleURL);
assert.ok(staleItem && staleItem.frame === "gone" && staleItem.frameReg > 0,
  "the evicted registration's queued capture is missing from the sync envelope");
const liveItem = parsed.find(item => item && item.url === liveURL);
assert.ok(liveItem && liveItem.frame === "live" && liveItem.frameReg > 0,
  "the live registration's capture is missing from the sync envelope");

process.stdout.write(JSON.stringify({ sync: sync }));
`

// TestWave4LaneO1LFullSyncAckPrunesQueueAndHistory reproduces both paths from Codex Re-Review #11:
// acknowledging a full sync must prune omitted registrations from both the unsent capture queue
// (leftovers past MAX_CHARS) and mediaHistory (replayed by manual drains), while keeping live
// registrations and brand-new registrations created after the full-sync table was built.
func TestWave4LaneO1LFullSyncAckPrunesQueueAndHistory(t *testing.T) {
	node := mustNode(t)
	bridge := NewSnifferBridge()
	preloadPath := writeTemp(t, "preload.js", bridge.PreloadScript())
	harnessPath := writeTemp(t, "laneO1l-ack-prunes.cjs", laneO1LFullSyncAckPrunesHarnessJS)
	out, err := exec.Command(node, harnessPath, preloadPath, bridge.Secret()).Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && len(exitErr.Stderr) > 0 {
			t.Fatalf("full-sync ack prune harness failed: %v\n%s", err, exitErr.Stderr)
		}
		t.Fatalf("full-sync ack prune harness failed: %v", err)
	}
	var payloads struct {
		Sync     string `json:"sync"`
		Periodic string `json:"periodic"`
		Manual   string `json:"manual"`
	}
	if err := json.Unmarshal(out, &payloads); err != nil {
		t.Fatalf("harness printed %q, which is not JSON: %v", out, err)
	}

	const page = "https://video.example/watch"
	const liveURL = "https://cdn.example/live-kept.m3u8"
	const postSyncURL = "https://cdn.example/post-sync-new.m3u8"

	syncDrain := ParseSnifferDrain(payloads.Sync)
	periodicDrain := ParseSnifferDrain(payloads.Periodic)
	manualDrain := ParseSnifferDrain(payloads.Manual)

	if _, ok := syncDrain.FrameEpochs[frameRetireSyncKey]; !ok {
		t.Fatalf("sync drain missing full-sync sentinel: %v", syncDrain.FrameEpochs)
	}
	if _, ok := periodicDrain.FrameEpochs[frameRetireSyncKey]; ok {
		t.Fatal("periodic drain after ack repeated full-sync sentinel")
	}
	if _, ok := manualDrain.FrameEpochs[frameRetireSyncKey]; ok {
		t.Fatal("manual drain after ack repeated full-sync sentinel")
	}

	c := NewStreamCollector()
	for _, d := range []SnifferDrain{syncDrain, periodicDrain, manualDrain} {
		c.RetireFrameEpochs(d.FrameEpochs)
		for _, stream := range d.Streams(page, "", "") {
			c.Add(stream)
		}
	}

	for _, label := range []struct {
		name  string
		drain SnifferDrain
	}{
		{"sync", syncDrain},
		{"periodic", periodicDrain},
		{"manual", manualDrain},
	} {
		for _, stream := range label.drain.Streams(page, "", "") {
			if stream.frame == "gone" {
				t.Errorf("%s drain emitted omitted registration capture: %+v", label.name, stream)
			}
		}
	}

	// Verify the manual drain itself replays both surviving registrations from mediaHistory
	// (not just the combined collector supplied by the periodic drain).
	manualGot := map[string]bool{}
	for _, stream := range manualDrain.Streams(page, "", "") {
		manualGot[stream.URL] = true
	}
	if !manualGot[liveURL] {
		t.Errorf("manual drain did not replay live registration capture %s: %v", liveURL, manualGot)
	}
	if !manualGot[postSyncURL] {
		t.Errorf("manual drain did not replay post-sync registration capture %s: %v", postSyncURL, manualGot)
	}

	got := map[string]bool{}
	for _, stream := range c.List() {
		got[stream.URL] = true
		if stream.frame == "gone" {
			t.Errorf("collector retained omitted registration capture: %+v", stream)
		}
	}
	if !got[liveURL] {
		t.Errorf("live registration capture %s was lost: %v", liveURL, got)
	}
	if !got[postSyncURL] {
		t.Errorf("post-sync new registration capture %s was lost: %v", postSyncURL, got)
	}
}

const laneO1LFullSyncAckPrunesHarnessJS = laneO1JPageHarnessJS + `
const { top, send } = makeTop();
const liveURL = "https://cdn.example/live-kept.m3u8";
const postSyncURL = "https://cdn.example/post-sync-new.m3u8";

// Queue 50 large captures (~7.6 KB each -> ~380 KB > 256 KB MAX_CHARS) on "gone" so a single
// full-sync envelope hits the payload cap and leaves unsent captures in the queue AND populates
// mediaHistory.
const pad = "x".repeat(7400);
for (let i = 0; i < 50; i++) {
  send("gone", "https://cdn.example/omitted-" + i + ".m3u8?pad=" + pad, "https://gone.example", 1);
}

// 129 churn registrations evict "gone" from the 128-entry frame table and overflow the 128-entry
// pendingRetirements queue, arming a full sync.
for (let i = 0; i < 129; i++) {
  const frame = "churn-" + i;
  const origin = "https://churn" + i + ".example";
  send(frame, null, origin, 1);
  send(frame, null, origin, 2);
}

// A live registration arrives with its own capture (pushed at the tail behind the 50 "gone"
// captures, so it also stays queued past MAX_CHARS and must be delivered on the periodic drain).
send("live", liveURL, "https://live.example", 1);

// First drain delivers the full-sync sentinel + first chunk of captures, leaving leftover "gone"
// captures AND the tail "live" capture queued behind MAX_CHARS.
const sync = bridgeCall(top.context, "drain", false, true, "", "");
const syncPage = pageOf(sync);
assert.ok(syncPage && syncPage.__kankanRetireSync === true, "first drain did not carry full sync");
const syncItems = JSON.parse(sync);
const goneInSync = syncItems.filter(item => item && item.frame === "gone").length;
assert.ok(goneInSync > 0 && goneInSync < 50,
  "expected MAX_CHARS to leave leftover omitted captures in queue, got goneInSync=" + goneInSync);
const syncBatch = batchIDOf(sync);
assert.match(syncBatch, /^kb-/, "full sync drain did not allocate a batch ID");

// Before the host acknowledges the full sync, a brand-new registration arrives with a capture.
// Its registration token is strictly greater than maxReg at sync build time, so it must survive.
send("fresh", postSyncURL, "https://fresh.example", 1);

// Periodic drain acknowledges the full sync. All leftover "gone" captures must be pruned from the
// queue so none are emitted now that the sentinel is gone.
const periodic = bridgeCall(top.context, "drain", false, true, syncBatch, "");
const periodicItems = JSON.parse(periodic);
for (const item of periodicItems) {
  if (item && item.frame === "gone") {
    assert.fail("periodic drain after full-sync ack emitted leftover omitted capture: " + item.url);
  }
}
const periodicBatch = batchIDOf(periodic);

// Manual drain (force=true) replays mediaHistory. Omitted "gone" captures must have been pruned
// from mediaHistory too, while "live" and "fresh" survive and are replayed by the manual drain.
const manual = bridgeCall(top.context, "drain", true, true, periodicBatch, "");
const manualItems = JSON.parse(manual);
let manualSawLive = false;
let manualSawFresh = false;
for (const item of manualItems) {
  if (item && item.frame === "gone") {
    assert.fail("manual drain after full-sync ack replayed omitted capture from mediaHistory: " + item.url);
  }
  if (item && item.url === liveURL && item.frame === "live") { manualSawLive = true; }
  if (item && item.url === postSyncURL && item.frame === "fresh") { manualSawFresh = true; }
}
assert.ok(manualSawLive, "manual drain did not replay live capture from mediaHistory");
assert.ok(manualSawFresh, "manual drain did not replay post-sync fresh capture from mediaHistory");

process.stdout.write(JSON.stringify({ sync: sync, periodic: periodic, manual: manual }));
`
