// Embedded inside the preload closure. Only the current frame reads its own
// page state and already-loaded responses. Extraction initiates no requests.
var site = null;
var blobTimeline = null;
var blobVideo = null;
var blobSource = "";
var endsWith = bindCall(String.prototype.endsWith);
var startsWith = bindCall(String.prototype.startsWith);
var stateSeen = new WeakMap();
var stateText = "";
var parsedState = null;
var routeExcluded = new Set();
var apiReads = 0;
var maxJSONBytes = 512 * 1024;

function currentBlobTimeline() {
  return blobVideo && blobVideo.isConnected !== false && blobVideo.readyState >= 1 && blobVideo.currentSrc === blobSource ? blobTimeline : null;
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
    return { __proto__: null, mediaMode: "vod", durationSec: seconds, domTimeline: true };
  }
  return seconds === Infinity ? { __proto__: null, mediaMode: "live", domTimeline: true } : null;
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
    if (item.frame !== (topFrame ? "" : batchPrefix) || item.epoch !== epoch ||
        item.durationSec || item.source === "media.hint" || item.source === "site.chapter") { continue; }
    report(item.url, item.mime, item.source, item.at, timeline);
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
    if (routeExcluded.has(urlHref(u)) || !mediaHost(u.hostname) || pathExtension(urlPath(raw)) || !u.pathname.slice(1) || playAPI(raw)) { return ""; }
    // Only dedicated playback hosts and distinctive media paths qualify without
    // a MIME type or a player-state reference. The page/API hosts also serve HTML.
    if ((site.directHosts || []).some(d => inDomain(u.hostname, d)) ||
        (site.directPrefixes || []).some(p => startsWith(urlHostname(u), p)) ||
        (site.directPaths || []).some(p => startsWith(urlPathname(u), p))) {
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

function trackURLs(track) {
  var urls = [];
  var allowBase64 = site.id === "ixigua";
  function add(value) {
    var url = mediaURL(value, allowBase64);
    if (url) { urls.push(url); }
  }
  ["baseUrl", "base_url", "main_url", "mainUrl"].forEach(key => add(own(track, key)));
  ["backupUrl", "backup_url", "backupUrls", "backup_urls"].forEach(key => {
    var backup = own(track, key);
    if (!Array.isArray(backup)) { add(backup); return; }
    for (var i = 0; i < Math.min(16, backup.length); i++) { add(own(backup, i)); }
  });
  return urls;
}

function excludeSiteURL(url) {
  if (!url || routeExcluded.has(url) || routeExcluded.size >= 512) { return; }
  routeExcluded.add(url);
  var key = captureKey({ url: url, frame: topFrame ? "" : batchPrefix, epoch: epoch });
  if (mediaHistory[mediaHistoryMap[key]] || emittedMedia[key]) { report(url, "", "site.suppressed"); }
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
    for (var a = 0; a < Math.min(32, audios.length); a++) {
      var candidates = trackURLs(own(audios, a));
      audio = audio || candidates[0];
      candidates.forEach(excludeSiteURL);
    }
  }
  for (var v = 0; v < Math.min(32, videos.length); v++) {
    var track = own(videos, v);
    var height = seconds(own(track, "height") || own(track, "vheight"));
    emit(trackURLs(track)[0], "video/mp4", duration, height ? height + "P" : own(track, "definition"), audio, "site.dash");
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

function identifier(value) {
  if (isSafeInteger(value) && value > 0) { value = String(value); }
  return typeof value === "string" && /^[a-zA-Z0-9_=-]{1,96}$/.test(value) ? value : "";
}

function routeMedia() {
  var u = new nativeURL(frameHref()), path = urlPathname(u), query = u.searchParams;
  var match;
  switch (site.id) {
  case "bilibili":
    match = /^\/video\/(BV[\w]+|av\d+)(?:\/|$)/.exec(path);
    return { id: match ? match[1] : "", cid: identifier(query.get("cid")), part: identifier(query.get("p")) || "1" };
  case "ixigua": match = /^\/(?:video\/)?(\d+)(?:\/|$)/.exec(path); break;
  case "douyin": match = /^\/video\/(\d+)(?:\/|$)/.exec(path); break;
  case "xiaohongshu": match = /^\/(?:explore|discovery\/item)\/([\w-]+)(?:\/|$)/.exec(path); break;
  case "youku":
    match = /^\/v_show\/id_([\w=-]+)(?:\.html|\/|$)/.exec(path);
    return { id: match ? identifier(match[1]).replace(/=+$/, "") : "" };
  case "tencent-video": match = /^\/x\/(?:page\/|cover\/[\w-]+\/)([\w-]+)(?:\.html|\/|$)/.exec(path); break;
  case "mgtv": match = /^\/(?:b\/\d+\/|l\/)(\d+)(?:\.html|\/|$)/.exec(path); break;
  }
  return { id: match ? identifier(match[1]) : "" };
}

function objectMedia(obj) {
  function first(keys) {
    for (var i = 0; i < keys.length; i++) {
      var value = identifier(own(obj, keys[i]));
      if (value) { return value; }
    }
    return "";
  }
  switch (site.id) {
  case "bilibili":
    var aid = first(["aid", "avid"]);
    return { id: first(["bvid"]) || (aid ? "av" + aid : ""), cid: first(["cid"]) };
  case "ixigua": return { id: first(["item_id", "itemId", "group_id", "groupId"]) };
  case "douyin": return { id: first(["aweme_id", "awemeId"]) };
  case "xiaohongshu": return { id: first(["note_id", "noteId", "id"]) };
  case "iqiyi": return { id: first(["tvid", "tvId"]) };
  case "youku": return { id: first(["encodeid", "encodeId", "vid"]).replace(/=+$/, "") };
  case "tencent-video": return { id: first(["vid"]) };
  case "mgtv":
    var episode = first(["videoId", "vid", "video_id"]);
    return episode ? { id: episode } : { id: first(["clip_id", "clipId"]), clipOnly: true };
  case "cctv": return { id: first(["guid", "pid", "videoCenterId"]) };
  }
  return { id: "" };
}

function apiMedia(raw) {
  var query = new nativeURL(raw).searchParams;
  var obj = create(null);
  ["bvid", "avid", "aid", "cid", "item_id", "group_id", "aweme_id", "tvid", "videoId", "vid", "video_id", "clip_id", "clipId", "guid", "pid"].forEach(key => {
    obj[key] = query.get(key);
  });
  // The Youku API names the same value in the page path "vid".
  return objectMedia(obj);
}

function siteIdentity(identity) {
  if (!identity.id) { return ""; }
  if (site.id === "bilibili") { return identity.cid ? "bilibili:" + identity.id + ":" + identity.cid : ""; }
  return (site.id === "tencent-video" ? "tencent" : site.id) + ":" + identity.id;
}

function selectCurrentNote(root, id) {
  if (!id) { return undefined; }
  var map = own(own(root, "note"), "noteDetailMap");
  if (map) {
    var entry = own(map, id);
    var entryID = objectMedia(own(entry, "note")).id || objectMedia(entry).id;
    return !entryID || entryID === id ? entry : undefined;
  }
  var items = own(own(root, "data"), "items") || own(root, "items");
  if (!Array.isArray(items)) { return undefined; }
  for (var i = 0; i < Math.min(items.length, 128); i++) {
    var item = own(items, i);
    var card = own(item, "note_card") || own(item, "noteCard");
    if ((objectMedia(card).id || objectMedia(item).id) === id) { return card || item; }
  }
}

function playbackObject(obj) {
  if (site.id === "bilibili") { return own(obj, "data") || own(obj, "result") || obj; }
  if (site.id === "ixigua") {
    var packer = own(own(own(obj, "anyVideo"), "gidInformation"), "packerData");
    var resource = own(obj, "videoResource");
    if (typeof resource === "string" && resource.length <= maxJSONBytes) {
      if (resource !== stateText) {
        parsedState = parseJSON(resource);
        stateText = resource;
      }
      return parsedState;
    }
    return own(packer, "video") || resource || own(obj, "data") || obj;
  }
  return obj;
}

function compatibleMedia(route, identity) {
  if (route.id && identity.id && route.id !== identity.id) {
    // A Bilibili API can name a BV route by its numeric AV alias.
    if (site.id === "ixigua" || site.id === "douyin" ||
        site.id === "mgtv" && !identity.clipOnly ||
        site.id === "bilibili" && startsWith(route.id, "av") === startsWith(identity.id, "av")) { return false; }
  }
  return !route.cid || !identity.cid || route.cid === identity.cid;
}

// Walk a bounded portion of each response. Read data properties only, skip ad
// branches, and emit only named playback fields on this site's media hosts.
function extractSite(root, route, requestMedia) {
  var remaining = 1600, outputs = 0;
  var visited = new WeakSet();
  var chapters = [];
  var hasManifest = false;
  var data = own(root, "data") || root;
  var related = site.id === "mgtv" ? own(data, "info") : own(data, "video");
  var dataMedia = objectMedia(related);
  if (!compatibleMedia(route, requestMedia) || !compatibleMedia(route, dataMedia)) { return 0; }
  var rootMedia = {
    id: requestMedia.id || dataMedia.id || route.id,
    cid: requestMedia.cid || dataMedia.cid || route.cid
  };
  if (site.id === "mgtv") {
    rootMedia.id = (!requestMedia.clipOnly && requestMedia.id) || (!dataMedia.clipOnly && dataMedia.id) || route.id || rootMedia.id;
  }
  if (site.id === "bilibili" && startsWith(route.id, "BV") && startsWith(rootMedia.id, "av")) { rootMedia.id = route.id; }
  function publish(url, mime, duration, quality, audio, source, mediaID) {
    if (routeExcluded.has(url) || outputs >= 64) { return; }
    outputs++;
    if (typeof quality !== "string" || quality.length > 32) { quality = undefined; }
    report(url, mime, source, undefined, {
      __proto__: null, durationSec: duration, mediaMode: duration || source === "site.chapter" ? "vod" : undefined,
      audioURL: audio || undefined, quality: quality || undefined, mediaID: mediaID
    });
  }
  function walk(obj, depth, parent, inherited, identity, suppressed) {
    if (!obj || typeof obj !== "object" || depth > 14 || remaining <= 0 || outputs >= 64 || visited.has(obj)) { return; }
    visited.add(obj);
    suppressed = suppressed || (site.adFlags || []).some(key => own(obj, key) === true || own(obj, key) === 1);
    var local = site.id === "xiaohongshu" ? { id: "" } : objectMedia(obj);
    if (!suppressed && !compatibleMedia(route, local)) { return; }
    var localID = local.clipOnly && identity.id ? "" : local.id;
    identity = { id: localID || identity.id, cid: local.cid || identity.cid };
    if (site.id === "bilibili" && startsWith(route.id, "BV") && startsWith(identity.id, "av")) { identity.id = route.id; }
    var mediaID = siteIdentity(identity);
    function emit(raw, mime, duration, quality, audio, source) {
      var url = mediaURL(raw, site.id === "ixigua");
      if (!url) { return; }
      if (suppressed) { excludeSiteURL(url); return; }
      if (site.id === "cctv" && (mime === "application/vnd.apple.mpegurl" || pathExtension(urlPath(url)) === ".m3u8")) { hasManifest = true; }
      publish(url, mime, duration, quality, audio, source || "site.playurl", mediaID);
    }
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
        if (site.id === "cctv" && /^chapters\d*$/i.test(key) && Array.isArray(val)) {
          for (var c = 0; c < val.length && c < 64 && chapters.length < 64; c++) {
            var chapter = own(val, c), chapterURL = mediaURL(own(chapter, "url"), false);
            if (chapterURL) {
              var index = c + 1;
              chapters.push([chapterURL, "video/mp4", playbackDuration(chapter, 0), "#" + index,
                "", "site.chapter", mediaID ? mediaID + ":chapter:" + index : ""]);
            }
          }
        } else {
          walk(val, depth + 1, Array.isArray(obj) ? parent : key, duration, identity, suppressed);
        }
      } else if (typeof val === "string") {
        var field = Array.isArray(obj) ? parent : key;
        var flvField = stringLower(field) === "flv_pull_url" || stringLower(parent) === "flv_pull_url";
        if (!flvField && (/^(hls_url|hls[1-6]?|m3u8_?url|m3u8|m3u|hls_pull_url|hls_pull_url_map)$/i.test(field) || parent === "hls_pull_url_map")) {
          emit(val, "application/vnd.apple.mpegurl", duration);
        } else if (flvField || (site.id === "mgtv" && field === "info") || /^(masterUrl|backupUrls?|main_url|playUrl|play_url|url_list)$/i.test(field) ||
                   (field === "url" && /^(durl|chapters\d*|stream|streams|video|data)$/i.test(parent))) {
          var mime = flvField || val.length <= MAX_URL_LEN && pathExtension(urlPath(val)) === "flv" ? "video/x-flv" : "video/mp4";
          emit(val, mime, duration, own(obj, "qualityType"));
        } else if ((field === "vinfo" || field === "videoResource") && val.length <= maxJSONBytes && val[0] === "{") {
          try { walk(parseJSON(val), depth + 1, field, duration, identity, suppressed); } catch (e) {}
        }
      }
    }
  }
  var programDuration = site.id === "cctv" ? playbackDuration(related, 0) : 0;
  walk(root, 0, "", programDuration, rootMedia, false);
  if (!hasManifest) { chapters.forEach(args => publish.apply(null, args)); }
  return outputs;
}

function scanSiteState(force) {
  if (!site || !site.globals) { return; }
  var route = routeMedia();
  for (var i = 0; i < site.globals.length; i++) {
    try {
      var root = own(pageWindow, site.globals[i]);
      var obj = site.id === "xiaohongshu" ? selectCurrentNote(root, route.id) : playbackObject(root);
      if (!obj || typeof obj !== "object") { continue; }
      // Track the playback payload so a reused state container can publish a
      // replacement without recycling the previous route's streams.
      var payload = own(obj, "dash") || own(obj, "durl") || own(obj, "dynamic_video") || obj;
      if (typeof payload !== "object") { payload = obj; }
      var previous = stateSeen.get(payload);
      var identity = objectMedia(obj);
      if (site.id === "xiaohongshu") { identity.id = route.id; }
      if (!compatibleMedia(route, identity)) { continue; }
      if (previous) {
        if (previous.epoch === epoch && previous.emitted && !force) { continue; }
        // History edits and cached back navigation can present the same object
        // for the same media. A retained object cannot establish a new identity.
        if (previous.epoch !== epoch && (!route.id || previous.route.id !== route.id ||
            previous.route.cid !== route.cid || previous.route.part !== route.part)) { continue; }
      }
      stateSeen.set(payload, { epoch: epoch, route: route, emitted: extractSite(obj, route, identity) > 0 });
    } catch (e) {}
  }
}

function extractResponse(body, raw) {
  var route = routeMedia();
  if (site.id === "xiaohongshu") {
    extractSite(selectCurrentNote(body, route.id), route, { id: route.id });
    return;
  }
  extractSite(body, route, apiMedia(raw));
}

function inspectXHR(xhr, raw) {
  if (!playAPI(raw)) { return; }
  if (Number(xhr.getResponseHeader("content-length")) > maxJSONBytes) { return; }
  if (xhr.responseType === "json") { extractResponse(xhr.response, raw); return; }
  if (xhr.responseType && xhr.responseType !== "text") { return; }
  var body = xhr.responseText;
  if (typeof body === "string" && body.length <= maxJSONBytes) { extractResponse(parseJSON(body), raw); }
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
    extractResponse(parseJSON(text + decoder.decode()), raw);
  } catch (e) {} finally {
    if (timeout !== undefined) { clearTimeout(timeout); }
    if (reader) { apiReads--; try { reader.releaseLock(); } catch (e) {} }
  }
}
