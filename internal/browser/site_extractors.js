// Embedded inside the preload closure. Only the current frame reads its own
// page state and already-loaded responses. Extraction initiates no requests.
var site = null;
var blobTimeline = null;
var blobVideo = null;
var blobSource = "";
var endsWith = bindCall(String.prototype.endsWith);
var startsWith = bindCall(String.prototype.startsWith);
var stateSeen = new WeakMap();
var apiReads = 0;
var maxJSONBytes = 512 * 1024;

function currentBlobTimeline() {
  return blobVideo && blobVideo.isConnected !== false && blobVideo.currentSrc === blobSource ? blobTimeline : null;
}

try {
  var pageHost = urlHostname(new nativeURL(frameHref()));
  for (var si = 0; si < rules.length; si++) {
    if (rules[si].pages.indexOf(pageHost) >= 0) { site = rules[si]; break; }
  }
} catch (e) {}

function videoTimeline(video) {
  var seconds = video.duration;
  if (isFiniteNumber(seconds) && seconds > 0) {
    return { __proto__: null, mediaMode: "vod", durationSec: seconds };
  }
  return seconds === Infinity ? { __proto__: null, mediaMode: "live" } : null;
}

function applyBlobTimeline(video, timeline) {
  // Multiple players on a page cannot safely share a DOM timeline.
  var nodes = document.querySelectorAll("video");
  if (nodes.length !== 1 || nodes[0] !== video) { blobTimeline = null; return; }
  if (!timeline) { blobTimeline = null; return; }
  if (blobVideo === video && blobSource === video.currentSrc && blobTimeline && blobTimeline.mediaMode === timeline.mediaMode &&
      blobTimeline.durationSec === timeline.durationSec) { return; }
  var replaced = blobVideo && (blobVideo !== video || blobSource !== video.currentSrc);
  blobVideo = video;
  blobSource = video.currentSrc;
  blobTimeline = timeline;
  if (replaced) { return; }
  for (var i = 0; i < mediaHistory.length; i++) {
    var item = mediaHistory[i];
    if (item.frame !== (topFrame ? "" : batchPrefix) || item.epoch !== epoch || item.durationSec || item.source === "media.hint") { continue; }
    var info = { __proto__: null, mediaMode: timeline.mediaMode, durationSec: timeline.durationSec,
      audioURL: item.audioURL, quality: item.quality };
    report(item.url, item.mime, item.source, item.at, info);
  }
}

function inDomain(host, suffix) { return host === suffix || endsWith(host, "." + suffix); }

function playAPI(raw) {
  if (!site || !site.api) { return false; }
  var u = new nativeURL(raw);
  var host = urlHostname(u), path = urlPathname(u);
  for (var i = 0; i < site.api.length; i++) {
    var spec = site.api[i];
    if (inDomain(host, spec[0]) && (path === spec[1] || endsWith(spec[1], "/") && startsWith(path, spec[1]))) { return true; }
  }
  return false;
}

function mediaHost(host) {
  for (var i = 0; i < site.media.length; i++) {
    if (inDomain(host, site.media[i])) { return true; }
  }
  return false;
}

function siteMediaMime(raw) {
  if (!site || typeof raw !== "string" || raw.length > MAX_URL_LEN) { return ""; }
  try {
    var u = new nativeURL(raw);
    if (!mediaHost(u.hostname) || pathExtension(urlPath(raw)) || !u.pathname.slice(1) || playAPI(raw)) { return ""; }
    // Only dedicated playback hosts and distinctive media paths qualify without
    // a MIME type or a player-state reference. The page/API hosts also serve HTML.
    if ((site.directHosts || []).some(d => inDomain(u.hostname, d)) ||
        (site.directPrefixes || []).some(p => u.hostname.startsWith(p)) ||
        (site.directPaths || []).some(p => u.pathname.startsWith(p))) {
      return "video/mp4";
    }
  } catch (e) {}
  return "";
}

function own(obj, key) {
  if (!obj || typeof obj !== "object") { return undefined; }
  var d = getDescriptor(obj, key);
  return d && d.value;
}

function mediaURL(value, allowBase64) {
  if (typeof value !== "string" || value.length > MAX_URL_LEN || value.indexOf("\\") >= 0) { return ""; }
  if (allowBase64 && !/^(https?:)?\/\//i.test(value)) {
    try { value = atob(value); } catch (e) { return ""; }
  }
  if (!/^(https?:)?\/\//i.test(value)) { return ""; }
  var resolved = absoluteURL(value);
  try {
    var u = new nativeURL(resolved);
    if (mediaHost(u.hostname) && (!playAPI(resolved) || pathPriority(urlPath(resolved))) && !isStaticAssetURL(resolved) && u.pathname !== "/") { return resolved; }
  } catch (e) {}
  return "";
}

function trackURL(track) {
  return mediaURL(own(track, "baseUrl") || own(track, "base_url") || own(track, "main_url") || own(track, "mainUrl"), site.id === "ixigua");
}

function seconds(value) {
  if (typeof value !== "number" && (typeof value !== "string" || value.length > 24)) { return 0; }
  var n = Number(value);
  return isFiniteNumber(n) && n > 0 ? n : 0;
}

function playbackDuration(obj, inherited) {
  var duration = seconds(own(obj, "timelength")) / 1000 || seconds(own(obj, "videoDuration")) ||
    seconds(own(obj, "video_duration")) || inherited;
  if (site.id === "cctv") { duration = seconds(own(obj, "total")) || duration; }
  if (site.id === "tencent-video") { duration = seconds(own(obj, "td")) || duration; }
  if (site.id === "youku") {
    duration = seconds(own(obj, "milliseconds_video")) / 1000 || seconds(own(own(obj, "video"), "seconds")) || duration;
  }
  if (site.id === "xiaohongshu") { duration = seconds(own(own(obj, "video"), "duration")) / 1000 || duration; }
  if (site.id === "mgtv") { duration = seconds(own(own(obj, "info"), "duration")) || duration; }
  var local = seconds(own(obj, "duration"));
  if (local) { duration = site.id === "douyin" || site.id === "xiaohongshu" ? local / 1000 : local; }
  return duration;
}

function extractTracks(obj, duration, emit) {
  var videos = own(obj, "video") || own(obj, "dynamic_video_list");
  if (!Array.isArray(videos)) { return false; }

  var audios = own(obj, "audio") || own(obj, "dynamic_audio_list");
  var audio = "";
  if (Array.isArray(audios)) {
    for (var a = 0; a < Math.min(32, audios.length) && !audio; a++) { audio = trackURL(own(audios, a)); }
  }
  for (var v = 0; v < Math.min(32, videos.length); v++) {
    var track = own(videos, v);
    var height = seconds(own(track, "height") || own(track, "vheight"));
    emit(trackURL(track), "video/mp4", duration, height ? height + "P" : own(track, "definition"), audio, "site.dash");
  }
  return true;
}

function extractLiveLines(obj, duration, emit) {
  if (!Array.isArray(own(obj, "url_info"))) { return; }
  var info = own(obj, "url_info");
  for (var j = 0; j < Math.min(8, info.length); j++) {
    var line = own(info, j), host = own(line, "host"), extra = own(line, "extra") || "";
    var path = own(obj, "base_url");
    if (typeof host === "string" && typeof path === "string" && typeof extra === "string" &&
        host.length + path.length + extra.length <= MAX_URL_LEN) { emit(host + path + extra, "", duration); }
  }
}

function extractTencentLines(obj, duration, emit) {
  var lines = own(own(obj, "ul"), "ui"), file = own(obj, "fn"), vkey = own(obj, "fvkey");
  if (Array.isArray(lines)) {
    for (var t = 0; t < Math.min(16, lines.length); t++) {
      var line = own(lines, t), base = own(line, "url"), suffix = own(own(line, "hls"), "pt") || file;
      if (typeof base !== "string" || base.length > MAX_URL_LEN) { continue; }
      if (typeof suffix === "string" && suffix.length < MAX_URL_LEN && base.endsWith("/")) {
        emit(base + suffix + (suffix === file && typeof vkey === "string" && vkey.length < 2048 ? "?vkey=" + encodeURIComponent(vkey) : ""), "", duration);
      } else if (looksLikeMediaURL(base)) { emit(base, "", duration); }
    }
  }
}

// Walk a bounded portion of each response. Read data properties only, skip ad
// branches, and emit only named playback fields on this site's media hosts.
function extractSite(root) {
  var remaining = 1600, outputs = 0;
  var visited = new WeakSet();
  function emit(raw, mime, duration, quality, audio, source) {
    var url = mediaURL(raw, site.id === "ixigua");
    if (!url || outputs >= 64) { return; }
    outputs++;
    var timeline = currentBlobTimeline();
    duration = duration || (timeline && timeline.durationSec);
    if (typeof quality !== "string" || quality.length > 32) { quality = undefined; }
    report(url, mime, source || "site.playurl", undefined, {
      __proto__: null, durationSec: duration, mediaMode: duration ? "vod" : undefined,
      audioURL: audio || undefined, quality: quality || undefined
    });
  }
  function walk(obj, depth, parent, inherited) {
    if (!obj || typeof obj !== "object" || depth > 14 || remaining <= 0 || outputs >= 64 || visited.has(obj)) { return; }
    visited.add(obj);
    var duration = playbackDuration(obj, inherited);
    var dash = (site.id === "bilibili" || site.id === "ixigua") && extractTracks(obj, duration, emit);
    if (site.id === "bilibili" && own(obj, "base_url")) { extractLiveLines(obj, duration, emit); }
    if (site.id === "tencent-video" && own(obj, "ul")) { extractTencentLines(obj, duration, emit); }
    var count = 0;
    for (var key in obj) {
      if (++count > 128 || --remaining <= 0 || outputs >= 64) { break; }
      if (/^(ad|ads|advertisement|adInfo|adList|preroll|tracking|cover|thumbnail|poster|avatar|image_list|music|audio|dynamic_audio_list|dynamic_video_list)$/i.test(key) ||
          (key === "video" && dash)) { continue; }
      var val = own(obj, key);
      if (val && typeof val === "object") {
        walk(val, depth + 1, Array.isArray(obj) ? parent : key, duration);
      } else if (typeof val === "string") {
        var field = Array.isArray(obj) ? parent : key;
        if (/^(hls_url|hls[1-6]?|m3u8_?url|m3u8|m3u|hls_pull_url|hls_pull_url_map)$/i.test(field) || parent === "hls_pull_url_map") {
          emit(val, "application/vnd.apple.mpegurl", duration);
        } else if ((site.id === "mgtv" && field === "info") || /^(masterUrl|backupUrls?|main_url|playUrl|play_url|url_list|flv_pull_url)$/i.test(field) ||
                   parent === "flv_pull_url" ||
                   (field === "url" && /^(durl|chapters\d*|stream|streams|video|data)$/i.test(parent))) {
          emit(val, parent === "flv_pull_url" ? "video/x-flv" : "video/mp4", duration, own(obj, "qualityType"));
        } else if ((field === "vinfo" || field === "videoResource") && val.length <= maxJSONBytes && val[0] === "{") {
          try { walk(parseJSON(val), depth + 1, field, duration); } catch (e) {}
        }
      }
    }
  }
  walk(root, 0, "", 0);
  return outputs;
}

function scanSiteState(force) {
  if (!site || !site.globals) { return; }
  for (var i = 0; i < site.globals.length; i++) {
    var obj = own(pageWindow, site.globals[i]);
    if (site.id === "xiaohongshu") {
      var id = urlPathname(new nativeURL(frameHref())).split("/").filter(Boolean).pop();
      var notes = own(own(obj, "note"), "noteDetailMap");
      if (notes && id) { obj = own(notes, id); }
    }
    if (!obj || typeof obj !== "object") { continue; }
    // A retained global from the previous SPA route must never be relabelled.
    var previous = stateSeen.get(obj);
    if (previous !== undefined && (!force || previous !== epoch)) { continue; }
    try { if (extractSite(obj)) { stateSeen.set(obj, epoch); } } catch (e) {}
  }
}

function inspectXHR(xhr, raw) {
  if (!playAPI(raw)) { return; }
  if (Number(xhr.getResponseHeader("content-length")) > maxJSONBytes) { return; }
  if (xhr.responseType === "json") { extractSite(xhr.response); return; }
  if (xhr.responseType && xhr.responseType !== "text") { return; }
  var body = xhr.responseText;
  if (typeof body === "string" && body.length <= maxJSONBytes) { extractSite(parseJSON(body)); }
}

async function inspectFetch(response, raw, generation) {
  var reader, timeout;
  try {
    if (!playAPI(raw) || apiReads >= 3 || isMediaMime(response.headers.get("content-type")) ||
        Number(response.headers.get("content-length")) > maxJSONBytes) { return; }
    var clone = response.clone();
    reader = clone.body && clone.body.getReader();
    if (!reader) { return; }
    apiReads++;
    var expired = false;
    if (typeof setTimeout === "function") {
      timeout = setTimeout(function () { expired = true; reader.cancel().catch(function () {}); }, 10000);
    }
    var decoder = new TextDecoder(), text = "", size = 0, chunks = 0;
    for (;;) {
      var part = await reader.read();
      updateRoute();
      if (expired || generation !== captureGeneration || ++chunks > 4096) { reader.cancel().catch(function () {}); return; }
      if (part.done) { break; }
      size += part.value.byteLength;
      if (size > maxJSONBytes) { reader.cancel().catch(function () {}); return; }
      text += decoder.decode(part.value, { stream: true });
    }
    extractSite(parseJSON(text + decoder.decode()));
  } catch (e) {} finally {
    if (timeout !== undefined) { clearTimeout(timeout); }
    if (reader) { apiReads--; try { reader.releaseLock(); } catch (e) {} }
  }
}
