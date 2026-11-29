package browser

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Round 58 Codex sign-off fixes: iframe discoveries must be resolved against
// the observing frame's document.baseURI before they are posted to the top
// frame, and fetch/XHR response headers must expose extensionless HLS/DASH
// endpoints through their Content-Type.

type round58HarnessItem struct {
	URL    string `json:"url"`
	Mime   string `json:"mime"`
	Source string `json:"source"`
}

type round58HarnessPosted struct {
	Sniff struct {
		URL    string `json:"url"`
		Mime   string `json:"mime"`
		Source string `json:"source"`
	} `json:"__kankanSniff"`
}

type round58HarnessOutput struct {
	Queue  []round58HarnessItem   `json:"queue"`
	Posted []round58HarnessPosted `json:"posted"`
}

// round58RunSnifferHarness executes the injected preload script inside a Node
// vm acting as a child iframe (document.baseURI = the embed page, window.top is
// a different object), then exercises fetch and XHR. The harness prints the
// resulting window.__kankanSniffed queue and every postMessage payload as JSON.
func round58RunSnifferHarness(t *testing.T) round58HarnessOutput {
	t.Helper()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not available to execute the injected sniffer script")
	}
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "preload.js")
	if err := os.WriteFile(scriptPath, []byte(SnifferPreloadScript()), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, checkErr := exec.Command(nodePath, "--check", scriptPath).CombinedOutput(); checkErr != nil {
		t.Fatalf("node --check rejected the injected script: %v\n%s", checkErr, out)
	}
	harnessPath := filepath.Join(dir, "harness.js")
	if err := os.WriteFile(harnessPath, []byte(round58SnifferHarnessJS), 0o600); err != nil {
		t.Fatal(err)
	}
	out, runErr := exec.Command(nodePath, harnessPath, scriptPath).Output()
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) && len(exitErr.Stderr) > 0 {
			t.Fatalf("node harness failed: %v\n%s", runErr, exitErr.Stderr)
		}
		t.Fatalf("node harness failed: %v", runErr)
	}
	var parsed round58HarnessOutput
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("node harness output is not JSON: %v\n%s", err, out)
	}
	return parsed
}

// TestRound58CodexIframeURLsResolveAgainstFrameBaseURI covers the iframe
// defect: "seg/live.m3u8" discovered inside https://cdn.example/embed/player.html
// must become https://cdn.example/embed/seg/live.m3u8 before leaving the frame.
func TestRound58CodexIframeURLsResolveAgainstFrameBaseURI(t *testing.T) {
	preload := SnifferPreloadScript()
	for _, marker := range []string{
		"document.baseURI",
		"new URL(raw, base).href",
		"absoluteURL(",
	} {
		if !strings.Contains(preload, marker) {
			t.Errorf("preload script missing frame-resolution marker %q", marker)
		}
	}

	out := round58RunSnifferHarness(t)
	const wantURL = "https://cdn.example/embed/seg/live.m3u8"

	inQueue := false
	for _, item := range out.Queue {
		if item.URL == wantURL {
			inQueue = true
		}
		if item.URL == "https://top.example/watch/seg/live.m3u8" {
			t.Fatalf("iframe URL was resolved against the top frame: %q", item.URL)
		}
	}
	if !inQueue {
		t.Fatalf("iframe-relative URL missing from the queue; resolved entries: %+v", out.Queue)
	}
	inPosted := false
	for _, p := range out.Posted {
		if p.Sniff.URL == wantURL {
			inPosted = true
		}
	}
	if !inPosted {
		t.Fatalf("iframe-relative URL was not resolved before postMessage: %+v", out.Posted)
	}

	// Feeding the captured (already absolute) URL through the Go parser with the
	// top-level page URL must keep it unchanged rather than re-basing it.
	raw, err := json.Marshal(out.Queue)
	if err != nil {
		t.Fatal(err)
	}
	streams := ParseSniffedJSON(string(raw), "https://top.example/watch", "title", "ua")
	found := false
	for _, s := range streams {
		if s.URL == wantURL {
			found = true
			if s.Format != "hls" {
				t.Errorf("iframe stream format = %q, want hls", s.Format)
			}
		}
		if s.URL == "https://top.example/watch/seg/live.m3u8" {
			t.Fatalf("Go fallback re-based the already-absolute iframe URL: %q", s.URL)
		}
	}
	if !found {
		t.Fatalf("Go parser dropped the resolved iframe stream: %+v", streams)
	}
}

// TestRound58CodexResponseContentTypeCapturesExtensionlessStreams covers the
// response-header defect: /api/stream?id=7 and /api/dash?id=9 carry no media
// extension and are only identifiable via fetch/XHR Content-Type headers.
func TestRound58CodexResponseContentTypeCapturesExtensionlessStreams(t *testing.T) {
	preload := SnifferPreloadScript()
	for _, marker := range []string{
		`response.headers.get("content-type")`,
		"response.url || requestURL",
		`xhr.getResponseHeader("content-type")`,
		"xhr.responseURL || state.url",
		`"readystatechange"`,
		"__kankanXhrState",
	} {
		if !strings.Contains(preload, marker) {
			t.Errorf("preload script missing response-classification marker %q", marker)
		}
	}

	out := round58RunSnifferHarness(t)
	wantMIME := map[string]string{
		"https://cdn.example/api/stream?id=7": "application/vnd.apple.mpegurl; charset=utf-8",
		"https://cdn.example/api/dash?id=9":   "application/dash+xml",
	}
	gotMIME := make(map[string]string, len(wantMIME))
	for _, item := range out.Queue {
		if _, ok := wantMIME[item.URL]; ok {
			gotMIME[item.URL] = item.Mime
		}
	}
	for url, mime := range wantMIME {
		if gotMIME[url] != mime {
			t.Fatalf("captured MIME for %s = %q, want %q (queue: %+v)", url, gotMIME[url], mime, out.Queue)
		}
	}

	// End-to-end: ParseSniffedJSON classifies the extensionless URLs as HLS/DASH
	// and the collector keeps them.
	raw, err := json.Marshal(out.Queue)
	if err != nil {
		t.Fatal(err)
	}
	streams := ParseSniffedJSON(string(raw), "https://top.example/watch", "title", "ua")
	formats := make(map[string]string, len(streams))
	c := NewStreamCollector()
	for _, s := range streams {
		formats[s.URL] = s.Format
		c.Add(s)
	}
	if got := formats["https://cdn.example/api/stream?id=7"]; got != "hls" {
		t.Fatalf("extensionless fetch stream format = %q, want hls (streams: %+v)", got, streams)
	}
	if got := formats["https://cdn.example/api/dash?id=9"]; got != "dash" {
		t.Fatalf("extensionless XHR stream format = %q, want dash (streams: %+v)", got, streams)
	}
	if c.Count() < 2 {
		t.Fatalf("collector captured %d streams, want the HLS and DASH endpoints", c.Count())
	}
}

// TestRound58CodexMediaMIMETypesWithoutExtension pins Go-side classification
// for every response MIME type the browser fix can surface, including
// parameterized and case-mangled headers.
func TestRound58CodexMediaMIMETypesWithoutExtension(t *testing.T) {
	cases := []struct{ mime, want string }{
		{"application/vnd.apple.mpegurl", "hls"},
		{"application/vnd.apple.mpegurl; charset=utf-8", "hls"},
		{"application/x-mpegurl", "hls"},
		{"audio/mpegurl", "hls"},
		{"application/dash+xml", "dash"},
		{"application/dash+xml; charset=utf-8", "dash"},
		{"video/mp2t", "ts"},
		{"video/mp4", "mp4"},
		{"video/x-flv", "flv"},
		{"APPLICATION/VND.APPLE.MPEGURL; CHARSET=UTF-8", "hls"},
		{"Application/Dash+XML;charset=utf-8", "dash"},
	}
	for _, tc := range cases {
		format, kind, ok := ClassifyStreamURL("https://cdn.example/api/live/stream?id=123", tc.mime)
		if !ok {
			t.Errorf("ClassifyStreamURL(%q) rejected an extensionless media response", tc.mime)
			continue
		}
		if format != tc.want {
			t.Errorf("ClassifyStreamURL(%q) format = %q, want %q", tc.mime, format, tc.want)
		}
		if kind == StreamAd {
			t.Errorf("ClassifyStreamURL(%q) classified a plain endpoint as an ad", tc.mime)
		}
	}
}

// round58SnifferHarnessJS drives the injected script inside a child iframe
// context. It writes a JSON object {queue, posted} to stdout.
const round58SnifferHarnessJS = `"use strict";
const fs = require("fs");
const vm = require("vm");
const src = fs.readFileSync(process.argv[2], "utf8");
const posted = [];

function makeResponse(url, contentType) {
  return {
    url: url,
    headers: {
      get: function (name) {
        return String(name).toLowerCase() === "content-type" ? (contentType || null) : null;
      }
    }
  };
}

function FakeXHR() {
  this.readyState = 0;
  this.responseURL = "";
  this._headers = {};
  this._listeners = {};
}
FakeXHR.prototype.open = function (method, url) {
  this.readyState = 1;
  this._method = method;
  this._url = String(url);
};
FakeXHR.prototype.send = function () {};
FakeXHR.prototype.addEventListener = function (type, fn) {
  (this._listeners[type] || (this._listeners[type] = [])).push(fn);
};
FakeXHR.prototype.getResponseHeader = function (name) {
  return this._headers[String(name).toLowerCase()] || null;
};
FakeXHR.prototype.fire = function (type) {
  const list = this._listeners[type] || [];
  for (let i = 0; i < list.length; i++) { list[i].call(this, { type: type }); }
};

const context = {
  URL: URL,
  Promise: Promise,
  JSON: JSON,
  Date: Date,
  String: String,
  Object: Object,
  Array: Array,
  setTimeout: setTimeout,
  clearTimeout: clearTimeout,
  XMLHttpRequest: FakeXHR,
  fetch: function (input) {
    const target = typeof input === "string" ? input : (input && input.url);
    const info = String(target);
    if (info.indexOf("id=7") >= 0) {
      return Promise.resolve(makeResponse(
        "https://cdn.example/api/stream?id=7",
        "application/vnd.apple.mpegurl; charset=utf-8"));
    }
    return Promise.resolve(makeResponse("", ""));
  },
  document: {
    baseURI: "https://cdn.example/embed/player.html",
    readyState: "complete",
    documentElement: null,
    addEventListener: function () {},
    querySelectorAll: function () { return []; }
  },
  addEventListener: function () {}
};
context.window = context;
context.top = { postMessage: function (msg) { posted.push(msg); } };

vm.createContext(context);
vm.runInContext(src, context, { filename: "preload.js" });

(async function () {
  await context.fetch("seg/live.m3u8");
  await context.fetch("https://cdn.example/api/stream?id=7");
  await new Promise(function (resolve) { setTimeout(resolve, 0); });

  const xhr = new context.XMLHttpRequest();
  xhr.open("GET", "/api/dash?id=9");
  xhr.responseURL = "https://cdn.example/api/dash?id=9";
  xhr._headers["content-type"] = "application/dash+xml";
  xhr.readyState = 2;
  xhr.fire("readystatechange");

  const queue = context.window.__kankanSniffed || [];
  process.stdout.write(JSON.stringify({ queue: queue, posted: posted }));
})().catch(function (err) {
  process.stderr.write(String((err && err.stack) || err));
  process.exit(1);
});
`

// TestRound58CodexNonMediaMimeUpgradesToMedia reproduces the P2: an
// extensionless endpoint that first answers with text/plain (a probe or an
// error page) and only later with an HLS Content-Type used to keep the first
// non-media MIME, so ParseSniffedJSON dropped the stream. remember() must now
// upgrade an empty/non-media MIME to a recognized media one, and must never
// downgrade a recorded media MIME when a later HTML/error response arrives.
func TestRound58CodexNonMediaMimeUpgradesToMedia(t *testing.T) {
	preload := SnifferPreloadScript()
	for _, marker := range []string{
		"function isMediaMime(",
		"isMediaMime(mime) && !isMediaMime(buffer[i].mime)",
	} {
		if !strings.Contains(preload, marker) {
			t.Errorf("preload script missing MIME-upgrade marker %q", marker)
		}
	}

	queue := round58RunMimeUpgradeHarness(t)
	const streamURL = "https://cdn.example/api/live/stream?id=42"
	var gotMIME string
	for _, item := range queue {
		if item.URL == streamURL {
			gotMIME = item.Mime
		}
	}
	if gotMIME != "application/vnd.apple.mpegurl" {
		t.Fatalf("captured MIME for %s = %q, want application/vnd.apple.mpegurl (queue: %+v)",
			streamURL, gotMIME, queue)
	}

	// End-to-end: the upgraded entry is accepted as HLS instead of being
	// dropped as a non-media response.
	raw, err := json.Marshal(queue)
	if err != nil {
		t.Fatal(err)
	}
	streams := ParseSniffedJSON(string(raw), "https://cdn.example/watch", "title", "ua")
	c := NewStreamCollector()
	format := ""
	for _, s := range streams {
		if s.URL == streamURL {
			format = s.Format
			c.Add(s)
		}
	}
	if format != "hls" {
		t.Fatalf("extensionless upgraded stream format = %q, want hls (streams: %+v)", format, streams)
	}
	if c.Count() != 1 {
		t.Fatalf("collector captured %d streams, want exactly the upgraded HLS endpoint", c.Count())
	}
}

// round58RunMimeUpgradeHarness executes the injected preload script in a Node
// vm, drives the same extensionless URL through text/plain → HLS → text/html
// responses, and returns the resulting window.__kankanSniffed queue.
func round58RunMimeUpgradeHarness(t *testing.T) []round58HarnessItem {
	t.Helper()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not available to execute the injected sniffer script")
	}
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "preload.js")
	if err := os.WriteFile(scriptPath, []byte(SnifferPreloadScript()), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, checkErr := exec.Command(nodePath, "--check", scriptPath).CombinedOutput(); checkErr != nil {
		t.Fatalf("node --check rejected the injected script: %v\n%s", checkErr, out)
	}
	harnessPath := filepath.Join(dir, "mime-upgrade-harness.js")
	if err := os.WriteFile(harnessPath, []byte(round58MimeUpgradeHarnessJS), 0o600); err != nil {
		t.Fatal(err)
	}
	out, runErr := exec.Command(nodePath, harnessPath, scriptPath).Output()
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) && len(exitErr.Stderr) > 0 {
			t.Fatalf("node harness failed: %v\n%s", runErr, exitErr.Stderr)
		}
		t.Fatalf("node harness failed: %v", runErr)
	}
	var parsed struct {
		Queue []round58HarnessItem `json:"queue"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("node harness output is not JSON: %v\n%s", err, out)
	}
	return parsed.Queue
}

// TestRound58CodexUnsupportedMediaMimeDoesNotLockExtensionlessStream
// reproduces the P2: isMediaMime used to accept every audio/* and video/*
// type, so an extensionless endpoint answering audio/mpeg (or
// video/x-matroska) first was locked to a MIME that Go's ClassifyStreamURL
// discards, hiding the later application/vnd.apple.mpegurl or
// application/dash+xml response. The JS set now mirrors mediaMIMEFormat
// exactly, so unsupported types never count as media and a supported one can
// still upgrade the recorded guess.
func TestRound58CodexUnsupportedMediaMimeDoesNotLockExtensionlessStream(t *testing.T) {
	preload := SnifferPreloadScript()
	for mime := range mediaMIMEFormat {
		if !strings.Contains(preload, `case "`+mime+`":`) {
			t.Errorf("preload isMediaMime is missing Go-supported MIME %q", mime)
		}
	}
	for _, unsupported := range []string{`case "audio/mpeg":`, `case "video/x-matroska":`, `case "audio/mp4":`} {
		if strings.Contains(preload, unsupported) {
			t.Errorf("preload isMediaMime accepts Go-unsupported MIME marker %q", unsupported)
		}
	}
	for _, broad := range []string{`indexOf("audio/")`, `indexOf("video/")`} {
		if strings.Contains(preload, broad) {
			t.Errorf("preload still accepts every MIME via %s", broad)
		}
	}

	queue := round58RunUnsupportedMimeHarness(t)
	got := make(map[string]string, len(queue))
	for _, item := range queue {
		got[item.URL] = item.Mime
	}

	const (
		audioFirst = "https://cdn.example/api/live/a?id=1"
		plainFirst = "https://cdn.example/api/live/b?id=2"
		mkvFirst   = "https://cdn.example/api/live/c?id=3"
	)
	if mime := got[audioFirst]; mime != "application/vnd.apple.mpegurl; charset=utf-8" {
		t.Fatalf("audio/mpeg-first MIME = %q, want the later HLS type (queue: %+v)", mime, queue)
	}
	if mime := got[plainFirst]; mime != "text/plain" {
		t.Fatalf("text/plain-first MIME = %q, want text/plain (unsupported audio/mpeg must not upgrade it)", mime)
	}
	if mime := got[mkvFirst]; mime != "application/dash+xml" {
		t.Fatalf("video/x-matroska-first MIME = %q, want the later DASH type (queue: %+v)", mime, queue)
	}

	// End-to-end: the upgraded extensionless entries are classified by Go and
	// kept, while the permanently non-media one is dropped.
	raw, err := json.Marshal(queue)
	if err != nil {
		t.Fatal(err)
	}
	streams := ParseSniffedJSON(string(raw), "https://cdn.example/watch", "title", "ua")
	formats := make(map[string]string, len(streams))
	c := NewStreamCollector()
	for _, s := range streams {
		formats[s.URL] = s.Format
		c.Add(s)
	}
	if formats[audioFirst] != "hls" {
		t.Fatalf("audio/mpeg-first endpoint format = %q, want hls (streams: %+v)", formats[audioFirst], streams)
	}
	if formats[mkvFirst] != "dash" {
		t.Fatalf("video/x-matroska-first endpoint format = %q, want dash (streams: %+v)", formats[mkvFirst], streams)
	}
	if _, ok := formats[plainFirst]; ok {
		t.Fatalf("non-media endpoint was kept as %q", formats[plainFirst])
	}
	if c.Count() != 2 {
		t.Fatalf("collector captured %d streams, want the HLS and DASH endpoints", c.Count())
	}
}

// round58RunUnsupportedMimeHarness executes the injected preload script in a
// Node vm and drives three extensionless endpoints whose first response uses a
// MIME type the Go classifier does not support, then a supported one.
func round58RunUnsupportedMimeHarness(t *testing.T) []round58HarnessItem {
	t.Helper()
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not available to execute the injected sniffer script")
	}
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "preload.js")
	if err := os.WriteFile(scriptPath, []byte(SnifferPreloadScript()), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, checkErr := exec.Command(nodePath, "--check", scriptPath).CombinedOutput(); checkErr != nil {
		t.Fatalf("node --check rejected the injected script: %v\n%s", checkErr, out)
	}
	harnessPath := filepath.Join(dir, "unsupported-mime-harness.js")
	if err := os.WriteFile(harnessPath, []byte(round58UnsupportedMimeHarnessJS), 0o600); err != nil {
		t.Fatal(err)
	}
	out, runErr := exec.Command(nodePath, harnessPath, scriptPath).Output()
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) && len(exitErr.Stderr) > 0 {
			t.Fatalf("node harness failed: %v\n%s", runErr, exitErr.Stderr)
		}
		t.Fatalf("node harness failed: %v", runErr)
	}
	var parsed struct {
		Queue []round58HarnessItem `json:"queue"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("node harness output is not JSON: %v\n%s", err, out)
	}
	return parsed.Queue
}

// round58UnsupportedMimeHarnessJS drives one endpoint through audio/mpeg →
// HLS → text/html, one through text/plain → audio/mpeg, and one through
// video/x-matroska → DASH. It writes {queue} to stdout.
const round58UnsupportedMimeHarnessJS = `"use strict";
const fs = require("fs");
const vm = require("vm");
const src = fs.readFileSync(process.argv[2], "utf8");
const calls = {};

function makeResponse(url, contentType) {
  return {
    url: url,
    headers: {
      get: function (name) {
        return String(name).toLowerCase() === "content-type" ? (contentType || null) : null;
      }
    }
  };
}

function nextMime(id, seq) {
  const n = calls[id] || 0;
  calls[id] = n + 1;
  return seq[Math.min(n, seq.length - 1)];
}

const context = {
  URL: URL,
  Promise: Promise,
  JSON: JSON,
  Date: Date,
  String: String,
  Object: Object,
  Array: Array,
  setTimeout: setTimeout,
  clearTimeout: clearTimeout,
  fetch: function (input) {
    const target = typeof input === "string" ? input : (input && input.url);
    const url = String(target || "");
    if (url.indexOf("/api/live/a") >= 0) {
      return Promise.resolve(makeResponse(
        "https://cdn.example/api/live/a?id=1",
        nextMime("a", ["audio/mpeg", "application/vnd.apple.mpegurl; charset=utf-8", "text/html"])));
    }
    if (url.indexOf("/api/live/b") >= 0) {
      return Promise.resolve(makeResponse(
        "https://cdn.example/api/live/b?id=2",
        nextMime("b", ["text/plain", "audio/mpeg"])));
    }
    if (url.indexOf("/api/live/c") >= 0) {
      return Promise.resolve(makeResponse(
        "https://cdn.example/api/live/c?id=3",
        nextMime("c", ["video/x-matroska", "application/dash+xml"])));
    }
    return Promise.resolve(makeResponse("", ""));
  },
  document: {
    baseURI: "https://cdn.example/watch/page.html",
    readyState: "complete",
    documentElement: null,
    addEventListener: function () {},
    querySelectorAll: function () { return []; }
  },
  addEventListener: function () {}
};
context.window = context;

vm.createContext(context);
vm.runInContext(src, context, { filename: "preload.js" });

async function tick() {
  await new Promise(function (resolve) { setTimeout(resolve, 0); });
}

(async function () {
  const a = "https://cdn.example/api/live/a?id=1";
  await context.fetch(a); await tick();
  await context.fetch(a); await tick();
  await context.fetch(a); await tick();

  const b = "https://cdn.example/api/live/b?id=2";
  await context.fetch(b); await tick();
  await context.fetch(b); await tick();

  const c = "https://cdn.example/api/live/c?id=3";
  await context.fetch(c); await tick();
  await context.fetch(c); await tick();

  process.stdout.write(JSON.stringify({ queue: context.window.__kankanSniffed || [] }));
})().catch(function (err) {
  process.stderr.write(String((err && err.stack) || err));
  process.exit(1);
});
`
const round58MimeUpgradeHarnessJS = `"use strict";
const fs = require("fs");
const vm = require("vm");
const src = fs.readFileSync(process.argv[2], "utf8");
const STREAM = "https://cdn.example/api/live/stream?id=42";
let calls = 0;

function makeResponse(url, contentType) {
  return {
    url: url,
    headers: {
      get: function (name) {
        return String(name).toLowerCase() === "content-type" ? (contentType || null) : null;
      }
    }
  };
}

const context = {
  URL: URL,
  Promise: Promise,
  JSON: JSON,
  Date: Date,
  String: String,
  Object: Object,
  Array: Array,
  setTimeout: setTimeout,
  clearTimeout: clearTimeout,
  fetch: function (input) {
    const target = typeof input === "string" ? input : (input && input.url);
    if (String(target).indexOf("/api/live/stream") >= 0) {
      calls += 1;
      if (calls === 1) {
        return Promise.resolve(makeResponse(STREAM, "text/plain; charset=utf-8"));
      }
      if (calls === 2) {
        return Promise.resolve(makeResponse(STREAM, "application/vnd.apple.mpegurl"));
      }
      return Promise.resolve(makeResponse(STREAM, "text/html"));
    }
    return Promise.resolve(makeResponse("", ""));
  },
  document: {
    baseURI: "https://cdn.example/watch/page.html",
    readyState: "complete",
    documentElement: null,
    addEventListener: function () {},
    querySelectorAll: function () { return []; }
  },
  addEventListener: function () {}
};
context.window = context;

vm.createContext(context);
vm.runInContext(src, context, { filename: "preload.js" });

(async function () {
  await context.fetch(STREAM);
  await new Promise(function (resolve) { setTimeout(resolve, 0); });
  await context.fetch(STREAM);
  await new Promise(function (resolve) { setTimeout(resolve, 0); });
  await context.fetch(STREAM);
  await new Promise(function (resolve) { setTimeout(resolve, 0); });
  process.stdout.write(JSON.stringify({ queue: context.window.__kankanSniffed || [] }));
})().catch(function (err) {
  process.stderr.write(String((err && err.stack) || err));
  process.exit(1);
});
`
