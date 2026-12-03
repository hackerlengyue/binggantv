package browser

import (
	"os/exec"
	"strings"
	"testing"
)

// TestPreloadIDLessResponseCannotRestoreRejectedEpisode is the regression for
// Codex 6.2 Sol High Review #3 Finding 1.
//
// The site extractor fills a missing episode ID from the page route. That
// route-derived ID is display-only: an ID-less Tencent response must not
// confirm a manifest that an explicit mismatched episode already rejected, and
// must not clear the collector's episode block for it. Only an explicit
// matching request/response episode ID may lift the block.
func TestPreloadIDLessResponseCannotRestoreRejectedEpisode(t *testing.T) {
	const page = "https://v.qq.com/x/cover/cid1/ep1.html"
	const manifest = "https://apdcdn.tc.qq.com/episode.m3u8"

	b := NewSnifferBridge()
	preload := writeTemp(t, "preload.js", b.PreloadScript())
	drain := writeTemp(t, "drain.js", b.DrainScript(false, "", ""))
	harness := writeTemp(t, "fixture.cjs", siteFixtureHarness)

	exercise := `
		// 1. The page's own player loads the current episode's manifest.
		resource("` + manifest + `");
		const generic = capture();
		assert.deepEqual(generic.map(row => row.url), ["` + manifest + `"]);

		// 2. A prefetched ep2 response rejects that same manifest for this route.
		await api("https://v.qq.com/proxyhttp", {
			vinfo: JSON.stringify({vl: {vi: [{td: "60", vid: "ep2", ul: {ui: [{url: "https://apdcdn.tc.qq.com/", hls: {pt: "episode.m3u8"}}]}}]}})
		});
		const rejected = capture();
		assert.deepEqual(rejected.map(row => [row.url, row.source]),
			[["` + manifest + `", "site.suppressed"]]);

		// 3. An ID-less response falls back to the route ID for display only: it
		//    must not restore the rejected manifest (preload or host collector).
		await api("https://v.qq.com/proxyhttp", {
			vinfo: JSON.stringify({vl: {vi: [{td: "65", ul: {ui: [{url: "https://apdcdn.tc.qq.com/", hls: {pt: "episode.m3u8"}}]}}]}})
		});
		assert.deepEqual(capture(), []);

		// 4. An explicit matching ep1 response confirms the same manifest.
		await api("https://v.qq.com/proxyhttp", {
			vinfo: JSON.stringify({vl: {vi: [{td: "65", vid: "ep1", ul: {ui: [{url: "https://apdcdn.tc.qq.com/", hls: {pt: "episode.m3u8"}}]}}]}})
		});
		const confirmed = capture();
		assert.deepEqual(confirmed.map(row => [row.url, row.mediaID, row.confirmed]),
			[["` + manifest + `", "tencent:ep1", true]]);
	`

	out, err := exec.Command(mustNode(t), harness, preload, drain, page, "", exercise, b.Secret(), b.PropertyName()).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) < 4 {
		t.Fatalf("expected the four staged drains, got %d: %s", len(lines), out)
	}

	collector := NewStreamCollector()
	apply := func(line string) {
		t.Helper()
		for _, row := range ParseSniffedJSON(line, page, "Title", "UA") {
			collector.Add(row)
		}
	}

	// Stage 1: the generic capture enters the collector unconfirmed.
	apply(lines[0])
	rows := collector.List()
	if len(rows) != 1 || rows[0].URL != manifest || rows[0].confirmed {
		t.Fatalf("after generic capture: rows = %+v, want one unconfirmed %q", rows, manifest)
	}

	// Stage 2: the explicit ep2 rejection retracts and blocks it.
	apply(lines[1])
	if rows := collector.List(); len(rows) != 0 {
		t.Fatalf("after ep2 rejection: rows = %+v, want empty", rows)
	}

	// Stage 3 (the regression): an ID-less response must leave the block intact.
	apply(lines[2])
	if rows := collector.List(); len(rows) != 0 {
		t.Fatalf("ID-less response restored %q: rows = %+v, want empty", manifest, rows)
	}

	// Stage 4: an explicit matching ep1 response confirms and unblocks it.
	for _, line := range lines[3:] {
		apply(line)
	}
	rows = collector.List()
	if len(rows) != 1 || rows[0].URL != manifest || rows[0].MediaID != "tencent:ep1" || !rows[0].confirmed {
		t.Fatalf("after matching ep1 response: rows = %+v, want the confirmed tencent:ep1 stream", rows)
	}
}

// TestSitePlayurlWithoutEpisodeEvidenceCannotClearBlock pins the host-side half
// of Finding 1: the site.playurl source alone is not episode evidence, so a
// capture that does not carry the preload's explicit confirmation flag cannot
// clear a blocked capture.
func TestSitePlayurlWithoutEpisodeEvidenceCannotClearBlock(t *testing.T) {
	const page = "https://v.qq.com/x/cover/cid1/ep1.html"
	const manifest = "https://apdcdn.tc.qq.com/episode.m3u8"

	item := `[{"url":"` + manifest + `","source":"site.playurl","top":true,"href":"` + page + `","epoch":0,"mediaID":"tencent:ep1"}]`
	blocked := func(collector *StreamCollector) bool {
		key := captureKey(canonicalStreamKey(manifest), SniffedStream{topFrame: true})
		_, ok := collector.blocked[key]
		return ok
	}

	c := NewStreamCollector()
	c.blocked = map[streamCaptureKey]bool{captureKey(canonicalStreamKey(manifest), SniffedStream{topFrame: true}): false}

	rows := ParseSniffedJSON(item, page, "Title", "UA")
	if len(rows) != 1 || rows[0].confirmed {
		t.Fatalf("unconfirmed site.playurl parsed as confirmed: %+v", rows)
	}
	c.Add(rows[0])
	if got := c.List(); len(got) != 0 {
		t.Fatalf("unconfirmed site.playurl restored a blocked stream: %+v", got)
	}
	if !blocked(c) {
		t.Fatal("unconfirmed site.playurl cleared the episode block")
	}

	confirmedItem := `[{"url":"` + manifest + `","source":"site.playurl","top":true,"href":"` + page + `","epoch":0,"mediaID":"tencent:ep1","confirmed":true}]`
	rows = ParseSniffedJSON(confirmedItem, page, "Title", "UA")
	if len(rows) != 1 || !rows[0].confirmed {
		t.Fatalf("confirmed site.playurl did not parse as confirmed: %+v", rows)
	}
	c.Add(rows[0])
	got := c.List()
	if len(got) != 1 || got[0].URL != manifest || got[0].MediaID != "tencent:ep1" {
		t.Fatalf("confirmed site.playurl did not restore the stream: %+v", got)
	}
	if blocked(c) {
		t.Fatal("confirmed site.playurl left the episode block in place")
	}
}
