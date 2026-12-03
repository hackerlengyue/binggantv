// Embedded inside the preload closure. Only the current frame reads its own
// page state and already-loaded responses. Extraction initiates no requests.
var site = null;
var blobTimeline = null;
var blobVideo = null;
var blobSource = "";
var endsWith = bindCall(String.prototype.endsWith);
var startsWith = bindCall(String.prototype.startsWith);
var stateSeen = new WeakMap();
// stateRouteCIDs maps a validated "<route id>:<part>" pair to the CID the page's
// own player state reported for it, so a ?p=2 route can reject another part's
// prefetched CID.
var stateRouteCIDs = create(null);
// resolvedRouteCIDs records the CID each "<route id>:<part>" pair resolved to and
// whether validated page metadata (or the URL itself) supplied it. The pages entry
// supersedes the player-state fallback, and a superseded CID revalidates captures.
var resolvedRouteCIDs = create(null);
// routeParts records the parts of each video this preload instance has presented.
// A same-video transition between two parts proves the video is multipart even
// when neither part's CID has been resolved yet.
var routeParts = create(null);
// captureCIDs keeps bounded evidence of the CID each published capture named, so a
// target part CID resolved later can retract captures that belong to another part.
var captureCIDs = create(null);
var captureCIDOrder = privateList();
// emissionEvidence mirrors the collector's bounded retention. mediaHistory evicts
// the oldest equal-priority entry during a long drain, while the host keeps it, so
// a per-response retraction at its 64-URL cap must consult evidence that survives
// that eviction to prioritize a URL the host may still hold.
var emissionEvidence = create(null);
var emissionEvidenceOrder = privateList();
var maxEmissionEvidence = 64;
var stateText = "";
var parsedState = null;
var routeExcluded = new Set();
var routeRejected = new Set();
var routeConfirmed = new Set();
// routeConfirmedOwners maps each confirmed URL (for routeConfirmedEpoch) to the
// confirmation owners (retained state payload objects, or "response" for an
// independent API response) that confirmed it on this route. When a retained
// payload's own identity is later contradicted, removing that payload from a
// URL's owner set reveals whether any independent confirmation remains; if none
// does, the prior confirmation is void and must be retracted.
var routeConfirmedOwners = create(null);
var routeConfirmedEpoch = 0;
var maxStateOwnersPerURL = 8;
var apiReads = 0;
var maxJSONBytes = 512 * 1024;

function resetRouteConfirmedOwners() {
  if (routeConfirmedEpoch !== epoch) {
    routeConfirmedOwners = create(null);
    routeConfirmedEpoch = epoch;
  }
}

function recordConfirmedOwner(url, owner) {
  if (!url) { return; }
  resetRouteConfirmedOwners();
  var owners = routeConfirmedOwners[url];
  if (!owners) {
    if (objectKeys(routeConfirmedOwners).length >= 512) { return; }
    owners = new Set();
    routeConfirmedOwners[url] = owners;
  }
  if (!owner) {
    owners.add("response");
    return;
  }
  // Keep recent state owners across refreshes. An independent API response
  // remains evidence even if the page replaces its state many times.
  owners.delete(owner);
  owners.add(owner);
  if (owners.size > maxStateOwnersPerURL + Number(owners.has("response"))) {
    var oldest = null;
    owners.forEach(function (candidate) {
      if (oldest === null && candidate !== "response") { oldest = candidate; }
    });
    owners.delete(oldest);
  }
}

function retractPayloadConfirmation(url, owner, ownedByPayload) {
  if (!url || !owner) { return false; }
  resetRouteConfirmedOwners();
  var owners = routeConfirmedOwners[url];
  if (owners) {
    if (!owners.has(owner)) { return false; }
    owners.delete(owner);
    if (owners.size > 0) { return false; }
    delete routeConfirmedOwners[url];
    retractStaleCapture(url);
    return true;
  }
  if (!ownedByPayload) { return false; }
  retractStaleCapture(url);
  return true;
}

function currentBlobTimeline() {
  return blobVideo && blobVideo.isConnected !== false && blobVideo.readyState >= 1 && blobVideo.currentSrc === blobSource ? blobTimeline : null;
}

function normalizeHost(host) {
  host = stringLower(host || "");
  // Strip a single DNS trailing dot. A hostname that already ends in ".." is
  // malformed and must not lose one dot per nested check, which would let
  // "youku.com.." fold into "youku.com".
  return endsWith(host, ".") && !endsWith(host, "..") ? stringSlice(host, 0, -1) : host;
}

try {
  var pageHost = normalizeHost(urlHostname(new nativeURL(frameHref())));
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

function inDomain(host, suffix) {
  host = normalizeHost(host);
  suffix = normalizeHost(suffix);
  return host === suffix || endsWith(host, "." + suffix);
}

function playAPI(raw) {
  if (!site || !site.api) { return false; }
  var u = new nativeURL(raw);
  var host = normalizeHost(urlHostname(u)), path = urlPathname(u);
  for (var i = 0; i < site.api.length; i++) {
    var spec = site.api[i];
    if (inDomain(host, spec[0]) && (path === spec[1] || endsWith(spec[1], "/") && startsWith(path, spec[1]))) { return true; }
  }
  return false;
}

function mediaHost(host) {
  host = normalizeHost(host);
  for (var i = 0; i < site.media.length; i++) {
    if (inDomain(host, site.media[i])) { return true; }
  }
  return false;
}

function isRouteExcluded(url) {
  return routeExcluded.has(url) || routeRejected.has(url);
}

function siteMediaMime(raw) {
  if (!site || typeof raw !== "string" || raw.length > MAX_URL_LEN) { return ""; }
  try {
    var u = new nativeURL(raw);
    var host = normalizeHost(urlHostname(u));
    if (isRouteExcluded(urlHref(u)) || !mediaHost(host) || pathExtension(urlPath(raw)) || !u.pathname.slice(1) || playAPI(raw)) { return ""; }
    // Only dedicated playback hosts and distinctive media paths qualify without
    // a MIME type or a player-state reference. The page/API hosts also serve HTML.
    if ((site.directHosts || []).some(d => inDomain(host, d)) ||
        (site.directPrefixes || []).some(p => startsWith(host, p)) ||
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
    if (mediaHost(normalizeHost(urlHostname(u))) && (!playAPI(resolved) || pathPriority(urlPath(resolved))) && !isStaticAssetURL(resolved) && u.pathname !== "/") { return resolved; }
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

function knownCaptureEntry(url) {
  var key = captureKey({ url: url, frame: topFrame ? "" : batchPrefix, epoch: epoch });
  return mediaHistory[mediaHistoryMap[key]] || emittedMedia[key] || captures[seenMap[key]] || null;
}

function evictUnseenFromSet(set) {
  var victim = "";
  set.forEach(function (candidate) {
    if (!victim && !knownCaptureEntry(candidate)) { victim = candidate; }
  });
  if (victim) { set.delete(victim); return true; }
  return false;
}

function notifySuppressed(url, episodeMismatch) {
  if (mediaLookupEvicted || knownCaptureEntry(url)) {
    report(url, "", "site.suppressed", undefined, episodeMismatch ? { __proto__: null, episodeMismatch: true } : undefined);
  }
}

function excludeSiteURL(url) {
  if (!url || routeExcluded.has(url)) { return; }
  if (routeExcluded.size >= 512) {
    if (!mediaLookupEvicted && !knownCaptureEntry(url)) { return; }
    if (evictUnseenFromSet(routeExcluded)) {
      routeExcluded.add(url);
    }
  } else {
    routeExcluded.add(url);
  }
  routeRejected.delete(url);
  notifySuppressed(url, false);
}

// excludeRejectedURL records a playback URL named by a mismatched-episode
// response or branch. Matching episode evidence takes precedence, so a URL
// already confirmed for the current route is never suppressed, and a later
// matching response clears any prior rejection for that URL. Even when the
// 512-entry rejection cache is full, a known (or evicted-cache) capture still
// notifies the host so a wrong-episode stream is retracted from the collector.
function excludeRejectedURL(url) {
  if (!url || routeConfirmed.has(url) || routeExcluded.has(url) || routeRejected.has(url)) { return; }
  // A confirmed capture still queued for delivery protects its URL even after
  // the lookup caches evicted it and the routeConfirmed cap rejected the add.
  var known = knownCaptureEntry(url);
  if (known && known.confirmed === true) { return; }
  if (routeRejected.size >= 512) {
    if (!mediaLookupEvicted && !known) { return; }
    if (evictUnseenFromSet(routeRejected)) {
      routeRejected.add(url);
    }
  } else {
    routeRejected.add(url);
  }
  notifySuppressed(url, true);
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
      if (typeof suffix === "string" && suffix.length < MAX_URL_LEN && endsWith(base, "/")) {
        emit(base + suffix + (suffix === file && typeof vkey === "string" && vkey.length < 2048 ? "?vkey=" + encodeURIComponent(vkey) : ""), "", duration);
      } else if (looksLikeMediaURL(base)) { emit(base, "", duration); }
    }
  }
}

function identifier(value) {
  if (isSafeInteger(value) && value > 0) { value = String(value); }
  return typeof value === "string" && /^[a-zA-Z0-9_=-]{1,96}$/.test(value) ? value : "";
}

// identityMatchesRoute reports whether a payload's own explicit media ID names
// the page route. A Bilibili API may name a BV route by its numeric AV alias.
function identityMatchesRoute(route, identity) {
  if (!route.id || !identity || !identity.id || identity.clipOnly) { return false; }
  return identity.id === route.id ||
    site.id === "bilibili" && !!identity.aid && "av" + identity.aid === route.id;
}

// conflictingRouteAliases rejects a BV/AV alias that disagrees with the route's
// own numeric ID before any other identity work reads it.
function conflictingRouteAliases(route, identity) {
  if (site.id !== "bilibili" || !route.id || !identity) { return false; }
  if (startsWith(route.id, "av")) {
    return !!identity.aid && stringSlice(route.id, 2) !== identity.aid;
  }
  if (startsWith(route.id, "BV")) {
    return !!identity.bvid && route.id !== identity.bvid;
  }
  return false;
}

function identityKey(identity) {
  return (identity.id || "") + ":" + (identity.cid || "");
}

// explicitRouteMatch is the strict evidence test used to revalidate retained
// player state: the payload must name the route itself, and its CID when the
// route carries one.
function explicitRouteMatch(route, identity) {
  return !!identity && !!identity.id && !identity.clipOnly && identityMatchesRoute(route, identity) &&
    (!route.cid || identity.cid === route.cid);
}

// initialPagesCID resolves the selected part from the page's videoData pages
// list, after validating that the list describes the routed video.
function initialPagesCID(route) {
  try {
    var video = own(own(pageWindow, "__INITIAL_STATE__"), "videoData");
    if (!video || !identityMatchesRoute(route, objectMedia(video))) { return ""; }
    var pages = own(video, "pages");
    if (!Array.isArray(pages)) { return ""; }
    var directIdx = Number(route.part) - 1;
    if (isSafeInteger(directIdx) && directIdx >= 0 && directIdx < pages.length) {
      var directPage = own(pages, directIdx);
      var directCID = identifier(own(directPage, "cid"));
      if (directCID && String(own(directPage, "page")) === route.part) { return directCID; }
    }
    for (var i = 0; i < Math.min(1000, pages.length); i++) {
      var page = own(pages, i);
      var cid = identifier(own(page, "cid"));
      if (cid && String(own(page, "page")) === route.part) { return cid; }
    }
  } catch (e) {}
  return "";
}

// playerStateCID reads the CID the page's player-state globals report. It only
// counts when the state's own explicit ID names the route and the payload is
// not stale state retained from an earlier route or part.
function playerStateCID(route) {
  if (!site.globals) { return ""; }
  for (var i = 0; i < site.globals.length; i++) {
    try {
      var root = own(pageWindow, site.globals[i]);
      if (!root || typeof root !== "object") { continue; }
      var obj = playbackObject(root);
      if (!obj || typeof obj !== "object") { continue; }
      var identity = objectMedia(obj);
      if (!identity.cid || !identityMatchesRoute(route, identity)) { continue; }
      var payload = own(obj, "dash") || own(obj, "durl") || own(obj, "dynamic_video") || obj;
      if (typeof payload !== "object") { payload = obj; }
      var previous = stateSeen.get(payload);
      if (previous && previous.epoch !== epoch &&
          (previous.route.id !== route.id || previous.route.part !== route.part || previous.route.cid !== route.cid) &&
          previous.identity === identityKey(identity)) {
        continue;
      }
      return identity.cid;
    } catch (e) {}
  }
  return "";
}

// noteRoutePart records that this preload instance presented one part of a video
// route. A later part of the same video is proof the video is multipart.
function noteRoutePart(route) {
  if (site.id !== "bilibili" || !route.id || !route.part) { return; }
  var parts = routeParts[route.id];
  if (!parts) {
    // The active video is always tracked: at the cap evict the oldest video
    // record (FIFO) instead of refusing the insert, so a new video's part
    // transition still proves it is multipart.
    if (objectKeys(routeParts).length >= 64) {
      delete routeParts[objectKeys(routeParts)[0]];
    }
    parts = routeParts[route.id] = create(null);
  }
  if (!parts[route.part]) {
    if (objectKeys(parts).length >= 64) { delete parts[objectKeys(parts)[0]]; }
    parts[route.part] = true;
  }
}

// multipartRoute reports whether validated page metadata, a CID recorded for
// another part, or a same-video part transition shows this video has several
// parts. On such a route a capture stays provisional until the target part's own
// CID is resolved: a response for an earlier part must not be confirmed as this
// one.
function multipartRoute(route) {
  var key = route.id + ":" + route.part;
  var known = objectKeys(stateRouteCIDs);
  for (var i = 0; i < known.length; i++) {
    if (known[i] !== key && startsWith(known[i], route.id + ":")) { return true; }
  }
  // A verified CID the route URL or page metadata recorded for another part
  // still proves the video is multipart after that part's player state is gone.
  var resolved = objectKeys(resolvedRouteCIDs);
  for (var r = 0; r < resolved.length; r++) {
    var entry = resolvedRouteCIDs[resolved[r]];
    if (resolved[r] !== key && startsWith(resolved[r], route.id + ":") && entry && entry.verified) { return true; }
  }
  // Navigating from one part of this video to another proves it is multipart
  // even when neither part's CID was ever resolved.
  var parts = route.id ? routeParts[route.id] : undefined;
  if (parts) {
    var seen = objectKeys(parts);
    for (var p = 0; p < seen.length; p++) {
      if (seen[p] !== route.part) { return true; }
    }
  }
  try {
    var video = own(own(pageWindow, "__INITIAL_STATE__"), "videoData");
    if (!video || !identityMatchesRoute(route, objectMedia(video))) { return false; }
    var pages = own(video, "pages");
    if (!Array.isArray(pages) || !pages.length) { return false; }
    // A list without an entry for the routed part is part metadata that has not
    // arrived yet, not proof the route is single-part.
    return pages.length > 1 || route.part !== "1";
  } catch (e) {}
  return false;
}

// routeCIDVerified reports whether the route's resolved CID came from validated
// page metadata or the URL itself, rather than the page's runtime player state.
function routeCIDVerified(route) {
  if (!route.id || !route.cid) { return false; }
  // The route URL and validated page metadata name the CID directly: trust it
  // even when the bounded history had no room for its entry.
  if (route.cidVerified === true) { return true; }
  var known = resolvedRouteCIDs[route.id + ":" + route.part];
  return !!(known && known.verified && known.cid === route.cid);
}

// routeCIDTrusted reports whether the route's CID is authoritative: the route URL
// or validated page metadata supplied it. A CID read from the page's runtime player
// state is only a hint -- a response naming another CID may be the part this route
// actually targets -- so it must never reject or suppress a response.
function routeCIDTrusted(route) {
  return !!(route.id && route.cid && routeCIDVerified(route));
}

// noteRouteCID records the CID a route resolved to. Whenever a route establishes
// or changes its CID, captures already published for that route must be checked
// against it: a capture whose own CID belongs to another part is retracted. An
// unverified player-state hint is not authoritative and never retracts.
function noteRouteCID(route, cid, verified) {
  if (!route.id) { return; }
  var key = route.id + ":" + route.part;
  var previous = resolvedRouteCIDs[key];
  if (previous && previous.cid === cid) {
    if (verified && !previous.verified) {
      // The first verification of a hinted CID is authoritative even when the
      // numeric value is unchanged: captures recorded under another CID belong
      // to a different part and must be retracted now.
      previous.verified = true;
      revalidateRouteCaptures(route, cid);
    }
    return;
  }
  // A CID validated by page metadata is never downgraded by a stale fallback.
  if (previous && previous.verified && !verified) { return; }
  // The active route is always tracked: evict a bounded history entry instead
  // of refusing the insert at the cap.
  if (!previous && objectKeys(resolvedRouteCIDs).length >= 64) { evictResolvedRouteCID(); }
  resolvedRouteCIDs[key] = { __proto__: null, cid: cid, verified: verified };
  // An unverified player-state hint may name another part, so it must never
  // retract a capture. Only URL- or page-verified evidence is authoritative.
  if (verified) { revalidateRouteCaptures(route, cid); }
}

// evictResolvedRouteCID drops one bounded route-CID history entry to make room
// for the active route. Unverified hints are less valuable than verified page
// metadata, so they are evicted first.
function evictResolvedRouteCID() {
  var keys = objectKeys(resolvedRouteCIDs);
  if (!keys.length) { return; }
  var victim = keys[0];
  for (var i = 0; i < keys.length; i++) {
    var entry = resolvedRouteCIDs[keys[i]];
    if (!entry || !entry.verified) { victim = keys[i]; break; }
  }
  delete resolvedRouteCIDs[victim];
}

// revalidateRouteCaptures retracts every recorded capture of this route part
// whose own CID no longer matches the resolved CID, so a part switch cannot
// leave the previous part's stream confirmed for this one. A confirmed-empty
// record names no episode, so no route CID can contradict it.
function revalidateRouteCaptures(route, cid) {
  var prefix = route.id + ":" + route.part + ":";
  var kept = privateList(), stale = privateList();
  for (var i = 0; i < captureCIDOrder.length; i++) {
    var key = captureCIDOrder[i];
    var capture = captureCIDs[key];
    if (!capture) { continue; }
    if (!startsWith(key, prefix) || !capture.cid || capture.cid === cid) { arrayPush(kept, key); continue; }
    delete captureCIDs[key];
    arrayPush(stale, capture.url);
  }
  captureCIDOrder = kept;
  for (var s = 0; s < stale.length; s++) { retractStaleCapture(stale[s]); }
}

// retractStaleCapture removes a capture whose recorded CID the route metadata
// has contradicted. The retraction is authoritative about the capture itself:
// its prior confirmation was based on the superseded CID, so the host must
// retire the entry even when it is marked confirmed.
function retractStaleCapture(url) {
  if (!url) { return; }
  resetRouteConfirmedOwners();
  routeConfirmed.delete(url);
  delete routeConfirmedOwners[url];
  if (routeRejected.size < 512) { routeRejected.add(url); }
  report(url, "", "site.suppressed", undefined, { __proto__: null, episodeMismatch: true, episodeStale: true });
}

// mediaIDCID extracts the episode CID from a Bilibili media ID. Chapter
// suffixes ("bilibili:BV1:11:chapter:2") keep the video's own CID.
function mediaIDCID(mediaID) {
  if (typeof mediaID !== "string" || !startsWith(mediaID, "bilibili:")) { return ""; }
  var rest = stringSlice(mediaID, 9);
  var colon = stringIndex(rest, ":");
  if (colon < 0) { return ""; }
  var cid = stringSlice(rest, colon + 1);
  var suffix = stringIndex(cid, ":");
  return suffix < 0 ? cid : stringSlice(cid, 0, suffix);
}

// recordCaptureCID keeps bounded per-route evidence of the CID the effective
// merged capture for a URL names. The host merges observations of one URL with
// confirmed-wins semantics, so the ledger mirrors that outcome: a confirming
// observation owns the CID (including an empty value), while a provisional
// observation never replaces a confirmed capture's CID. A confirmed-empty record
// must survive, because forgetting it lets a later provisional observation
// repopulate a CID and a verified route CID then retract a capture the page
// confirmed with no CID at all. A later verified route CID can retract exactly
// the captures that belong to another part.
function recordCaptureCID(route, url, mediaID, confirmed) {
  if (!route.id) { return; }
  var cid = mediaIDCID(mediaID);
  var key = route.id + ":" + route.part + ":" + url;
  var existing = captureCIDs[key];
  if (confirmed) {
    if (existing && existing.confirmed) {
      // A confirmed observation naming no episode does not clear the CID an
      // earlier confirmed capture of the same URL established.
      if (!cid) { return; }
    } else if (!cid) {
      // The confirming observation owns mediaID and named none: the effective
      // capture has no CID. Keep that confirmed-empty outcome so provisional
      // observations cannot repopulate it and revalidation skips the URL.
      if (existing) {
        existing.cid = "";
        existing.confirmed = true;
        return;
      }
      insertCaptureCID(key, { __proto__: null, cid: "", url: url, confirmed: true });
      return;
    }
    if (existing) { existing.cid = cid; existing.confirmed = true; return; }
    insertCaptureCID(key, { __proto__: null, cid: cid, url: url, confirmed: true });
    return;
  }
  // A provisional observation never overwrites a confirmed capture's CID, and
  // an empty provisional value leaves the effective (prior) CID in place.
  if (!cid || (existing && existing.confirmed)) { return; }
  if (existing) { existing.cid = cid; return; }
  insertCaptureCID(key, { __proto__: null, cid: cid, url: url, confirmed: false });
}

function insertCaptureCID(key, entry) {
  if (captureCIDOrder.length >= 128) {
    // The collector retains only its earliest equal-priority streams, so a FIFO
    // that drops their CID records loses the evidence needed to retract a
    // confirmed wrong-part capture. Evict a record the host is unlikely to hold.
    var victim = 0;
    for (var i = 0; i < captureCIDOrder.length; i++) {
      var held = captureCIDs[captureCIDOrder[i]];
      if (!held || !emissionEvidenceHeld(held.url)) { victim = i; break; }
    }
    var evicted = arraySplice(captureCIDOrder, victim, 1);
    if (evicted.length) { delete captureCIDs[evicted[0]]; }
  }
  captureCIDs[key] = entry;
  arrayPush(captureCIDOrder, key);
}

function emissionEvidenceKey(url) {
  return captureKey({ url: url, frame: topFrame ? "" : batchPrefix, epoch: epoch });
}

// recordEmissionEvidence keeps a bounded mirror of the emissions the host's
// collector may still hold. The eviction policy matches StreamCollector.Add: an
// incoming entry at or below the lowest held priority is dropped rather than
// displacing an equal-priority entry the host retained first.
function recordEmissionEvidence(url, priority) {
  var key = emissionEvidenceKey(url);
  if (hasOwn(emissionEvidence, key)) {
    if (priority > emissionEvidence[key]) { emissionEvidence[key] = priority; }
    return;
  }
  if (emissionEvidenceOrder.length >= maxEmissionEvidence) {
    var victim = -1, lowest = priority;
    for (var i = 0; i < emissionEvidenceOrder.length; i++) {
      var held = emissionEvidence[emissionEvidenceOrder[i]];
      if (held < lowest) {
        lowest = held;
        victim = i;
        if (lowest === 0) { break; }
      }
    }
    if (victim < 0) { return; }
    delete emissionEvidence[emissionEvidenceOrder[victim]];
    arraySplice(emissionEvidenceOrder, victim, 1);
  }
  emissionEvidence[key] = priority;
  arrayPush(emissionEvidenceOrder, key);
}

function forgetEmissionEvidence(url) {
  var key = emissionEvidenceKey(url);
  if (!hasOwn(emissionEvidence, key)) { return; }
  delete emissionEvidence[key];
  for (var i = 0; i < emissionEvidenceOrder.length; i++) {
    if (emissionEvidenceOrder[i] === key) { arraySplice(emissionEvidenceOrder, i, 1); return; }
  }
}

function emissionEvidenceHeld(url) {
  return hasOwn(emissionEvidence, emissionEvidenceKey(url));
}

function resetEmissionEvidence() {
  emissionEvidence = create(null);
  emissionEvidenceOrder = privateList();
}

// partRouteCID resolves the selected part of a Bilibili video route to its CID.
// Validated page metadata wins over the player-state fallback, so a stale early
// player-state CID cannot pin the wrong part forever. verified marks a CID that
// validated page metadata or the route URL itself supplied.
function partRouteCID(route) {
  if (site.id !== "bilibili" || !route.id || route.cid) { return { __proto__: null, cid: "", verified: false }; }
  var pagesCID = initialPagesCID(route);
  if (pagesCID) { return { __proto__: null, cid: pagesCID, verified: true }; }
  var key = route.id + ":" + route.part;
  var known = resolvedRouteCIDs[key];
  if (known && known.verified) { return { __proto__: null, cid: known.cid, verified: true }; }
  return { __proto__: null, cid: stateRouteCIDs[key] || playerStateCID(route), verified: false };
}

function routeMedia() {
  var u = new nativeURL(frameHref()), path = urlPathname(u), query = u.searchParams;
  var match;
  switch (site.id) {
  case "bilibili":
    match = /^\/video\/(BV[\w]+|av\d+)(?:\/|$)/.exec(path);
    var bilibiliRoute = { id: match ? match[1] : "", cid: identifier(query.get("cid")), part: identifier(query.get("p")) || "1" };
    noteRoutePart(bilibiliRoute);
    if (bilibiliRoute.cid) {
      // The URL itself names the CID, so it is authoritative even when the
      // bounded route-CID history is saturated.
      bilibiliRoute.cidVerified = true;
      noteRouteCID(bilibiliRoute, bilibiliRoute.cid, true);
    } else {
      // The selected part's CID is page metadata, not route text: pin it before
      // any response identity is compared against the route.
      var resolvedPart = partRouteCID(bilibiliRoute);
      bilibiliRoute.cid = resolvedPart.cid;
      if (resolvedPart.cid) {
        bilibiliRoute.cidVerified = resolvedPart.verified === true;
        noteRouteCID(bilibiliRoute, resolvedPart.cid, resolvedPart.verified);
      }
    }
    return bilibiliRoute;
  case "ixigua": match = /^\/(?:video\/)?(\d+)(?:\/|$)/.exec(path); break;
  case "douyin": match = /^\/video\/(\d+)(?:\/|$)/.exec(path); break;
  case "xiaohongshu": match = /^\/(?:explore|discovery\/item)\/([\w-]+)(?:\/|$)/.exec(path); break;
  case "youku":
    // Match the whole id segment first: padding may arrive percent-encoded
    // (XEP1%3D%3D), and the identifier validator must see the decoded value
    // before "=" padding is stripped or a mismatched episode slips through
    // with an empty route ID.
    match = /^\/v_show\/id_([^/]+?)(?:\.html|\/|$)/.exec(path);
    if (!match) { return { id: "" }; }
    var youkuID = match[1];
    try { youkuID = decodeURLComponent(youkuID); } catch (e) { return { id: "" }; }
    return { id: identifier(youkuID).replace(/=+$/, "") };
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
    var avid = first(["avid"]), aid = first(["aid"]) || avid, bvid = first(["bvid"]);
    return { id: bvid || (aid ? "av" + aid : ""), cid: first(["cid"]), aid: aid, avid: avid, bvid: bvid };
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

// selectCurrentNote resolves the note object for the route ID. It also reports
// whether the matched top-level entry/item/note/card itself names that ID.
// Only that explicit match is episode evidence: the noteDetailMap key alone
// (or a nested video.id, which objectMedia never reads here) is not.
function selectCurrentNote(root, id, contradicted) {
  if (!id) { return undefined; }
  var map = own(own(root, "note"), "noteDetailMap");
  if (map) {
    var entry = own(map, id);
    var entryID = objectMedia(own(entry, "note")).id || objectMedia(entry).id;
    if (!entryID || entryID === id) { return { obj: entry, evidenced: entryID === id }; }
    // The entry under this route's key explicitly names a different note. It
    // is still returned, with its real ID, so the caller can retract its
    // streams instead of leaving a provisional capture from the wrong note in
    // place: dropping it here silently skips the rejection walk.
    return { obj: entry, evidenced: false, id: entryID, mismatched: true };
  }
  var items = own(own(root, "data"), "items") || own(root, "items");
  if (!Array.isArray(items)) { return undefined; }
  var selected;
  for (var i = 0; i < Math.min(items.length, 128); i++) {
    var item = own(items, i);
    var card = own(item, "note_card") || own(item, "noteCard");
    var obj = card || item;
    var noteID = objectMedia(card).id || objectMedia(item).id;
    if (noteID === id) {
      if (!selected) { selected = { obj: obj, evidenced: true }; }
      if (!contradicted) { break; }
    } else if (contradicted && noteID) {
      var previous = stateSeen.get(obj);
      if (previous && previous.epoch === epoch) {
        arrayPush(contradicted, { obj: obj, id: noteID });
      }
    }
  }
  return selected;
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
    // A Bilibili API can name a BV route by its numeric AV alias, so a BV/AV
    // spelling difference alone is not a conflict -- but an explicit alias that
    // disagrees with the route's own ID is.
    if (site.id === "ixigua" || site.id === "douyin" ||
        site.id === "tencent-video" || site.id === "youku" ||
        site.id === "mgtv" && !identity.clipOnly ||
        site.id === "bilibili" && (startsWith(route.id, "av") === startsWith(identity.id, "av") ||
          conflictingRouteAliases(route, identity))) { return false; }
  }
  if (!route.cid || !identity.cid || route.cid === identity.cid) { return true; }
  // A player-state CID is provisional: a response naming another CID may be the
  // part this route actually targets, so it stays provisional instead of being
  // rejected as a mismatched episode. Only a URL- or page-verified CID conflicts.
  return site.id === "bilibili" && !routeCIDTrusted(route);
}

function conflictingBilibiliAliases(known, local) {
  return (local.avid && local.avid !== local.aid) ||
    (known.aid && local.aid && known.aid !== local.aid) ||
    (known.bvid && local.bvid && known.bvid !== local.bvid) ||
    (known.cid && local.cid && known.cid !== local.cid);
}

// Walk a bounded portion of each response. Read data properties only, skip ad
// branches, and emit only named playback fields on this site's media hosts.
//
// requestEvidenced says requestMedia.id came from the request itself (an API
// query parameter) rather than from the page route. Only an explicit request or
// response episode ID matching the route may confirm a URL; a route-derived ID
// is used for display and compatibility checks but never as episode evidence.
function extractSite(root, route, requestMedia, requestEvidenced, forceRejected, owner, priorConfirmed, confirmedOut) {
  var remaining = 1600, rejectionRemaining = 1600;
  var visitedAccepted = new WeakSet(), visitedConfirmed = new WeakSet();
  var visitedSuppressed = new WeakSet(), visitedRejected = new WeakSet();
  var chapters = [];
  var publishedURLs = new Set(), confirmedURLs = new Set(), rejectedURLs = new Set();
  var hasManifest = false;
  var bilibili = site.id === "bilibili";
  // On a multipart route a capture stays provisional until the target part's
  // own CID is resolved from validated page metadata or the URL itself. A
  // response for an earlier part must not be confirmed as this one, and an
  // unresolved CID leaves no evidence that the capture belongs to this part.
  var multipart = bilibili && multipartRoute(route);
  function confirmableCID(identity) {
    if (!route.cid) { return !multipart; }
    if (identity.cid !== route.cid) { return false; }
    return !multipart || routeCIDVerified(route);
  }
  // A Bilibili response may carry its payload under data or result: resolve the
  // envelope before reading video/response metadata aliases.
  var data = own(root, "data") || (bilibili ? own(root, "result") : undefined) || root;
  var related = site.id === "mgtv" ? own(data, "info") : own(data, "video");
  // A Xiaohongshu note's video object carries its own internal ID that is not
  // episode identity (walk() ignores it too).
  var dataMedia = site.id === "xiaohongshu" ? { id: "" } : objectMedia(related);
  function matchesEpisode(identity) {
    return !!route.id && !identity.clipOnly && (identity.id === route.id ||
      bilibili && !!identity.aid && "av" + identity.aid === route.id);
  }
  function isAdObject(obj) {
    return (site.adFlags || []).some(key => own(obj, key) === true || own(obj, key) === 1);
  }
  function conflictingIdentity(identity, local) {
    if (!compatibleMedia(route, local)) { return true; }
    if (bilibili) { return conflictingBilibiliAliases(identity, local); }
    if (identity.id && !identity.clipOnly && local.id && !local.clipOnly && identity.id !== local.id) {
      return site.id === "ixigua" || site.id === "douyin" ||
        site.id === "tencent-video" || site.id === "youku" || site.id === "mgtv";
    }
    return false;
  }
  function mergeIdentity(identity, local) {
    var localID = local.clipOnly && identity.id ? "" : local.id;
    return {
      id: localID || identity.id,
      cid: local.cid || identity.cid,
      aid: local.aid || identity.aid,
      bvid: local.bvid || identity.bvid,
      clipOnly: localID ? !!local.clipOnly : !!identity.clipOnly
    };
  }
  function displayMediaID(identity) {
    var displayID = identity.id;
    if (bilibili && startsWith(route.id, "BV") && startsWith(displayID, "av")) { displayID = route.id; }
    return siteIdentity({ id: displayID, cid: identity.cid || route.cid });
  }
  var requestConflict = !compatibleMedia(route, requestMedia);
  var dataConflict = !compatibleMedia(route, dataMedia);
  var rootMedia = {
    id: requestMedia.id || (!dataConflict ? dataMedia.id : "") || route.id,
    cid: requestMedia.cid || (!dataConflict ? dataMedia.cid : ""),
    aid: "",
    bvid: "",
    clipOnly: false
  };
  if (bilibili) {
    var routeAliases = {
      aid: startsWith(route.id, "av") ? stringSlice(route.id, 2) : "",
      bvid: startsWith(route.id, "BV") ? route.id : "",
      // Only a URL- or page-verified CID may conflict with a request or response;
      // an unverified player-state CID leaves the target part's response provisional.
      cid: routeCIDTrusted(route) ? route.cid : ""
    };
    requestConflict = requestConflict || conflictingBilibiliAliases(routeAliases, requestMedia);
    var knownAliases = {
      aid: requestMedia.aid || routeAliases.aid,
      bvid: requestMedia.bvid || routeAliases.bvid,
      cid: requestMedia.cid || routeAliases.cid
    };
    dataConflict = dataConflict || conflictingBilibiliAliases(knownAliases, dataMedia);
    rootMedia.aid = knownAliases.aid || (!dataConflict ? dataMedia.aid : "");
    rootMedia.bvid = knownAliases.bvid || (!dataConflict ? dataMedia.bvid : "");
    rootMedia.cid = requestMedia.cid || (!dataConflict ? dataMedia.cid : "");
  } else if ((site.id === "ixigua" || site.id === "douyin" || site.id === "tencent-video" ||
      site.id === "youku" || site.id === "mgtv") &&
      requestMedia.id && !requestMedia.clipOnly && dataMedia.id && !dataMedia.clipOnly && requestMedia.id !== dataMedia.id) {
    // Only sites whose response metadata is episode identity may conflict with
    // the request; other site payloads carry unrelated internal IDs.
    dataConflict = true;
  }
  if (site.id === "mgtv") {
    var episodeID = (!requestMedia.clipOnly && requestMedia.id) ||
      (!dataConflict && !dataMedia.clipOnly && dataMedia.id) || route.id;
    rootMedia.id = episodeID || rootMedia.id;
    rootMedia.clipOnly = !episodeID && !!(requestMedia.clipOnly || (!dataConflict && dataMedia.clipOnly));
  }
  var rootRejected = !!forceRejected || requestConflict || dataConflict;
  var rootEvidenced = !rootRejected && (
    (requestEvidenced && matchesEpisode(requestMedia)) ||
    (!dataConflict && matchesEpisode(dataMedia))
  );
  function knownCaptured(url) {
    var key = captureKey({ url: url, frame: topFrame ? "" : batchPrefix, epoch: epoch });
    // mediaHistory evicts the oldest equal-priority entry during a long drain,
    // while the host may still hold it: bounded emission evidence must keep
    // prioritizing such a URL for the per-response retraction quota.
    return !!(mediaHistory[mediaHistoryMap[key]] || emittedMedia[key] || captures[seenMap[key]] || emissionEvidenceHeld(url));
  }
  // recordRejected retracts a URL named by mismatched episode evidence. A URL
  // the page already captured (and the host may already hold) is prioritized
  // within the retraction quota: when the set is full it evicts the oldest
  // unseen entry, so a captured wrong-episode URL past the 64th candidate still
  // reaches the host.
  function recordRejected(url) {
    if (!url || rejectedURLs.has(url)) { return; }
    var known = knownCaptured(url);
    // Emission evidence mirrors the collector's retention, so a URL the host may
    // still hold outranks a URL present only in the recent drain caches: the
    // newest drain entries may already have been dropped by the full collector.
    var held = emissionEvidenceHeld(url);
    if (rejectedURLs.size >= 64) {
      if (!known) { return; }
      var victim = "";
      rejectedURLs.forEach(function (candidate) {
        if (victim) { return; }
        if (held ? !emissionEvidenceHeld(candidate) : !knownCaptured(candidate)) { victim = candidate; }
      });
      if (!victim) { return; }
      rejectedURLs.delete(victim);
    }
    rejectedURLs.add(url);
  }
  // publish reports a playback URL. confirmed is true only when this URL was
  // named by an explicit request or response episode ID matching the page
  // route. A route-derived fallback ID keeps its display value but may never
  // clear a prior episode-mismatch rejection or confirm the stream to Go.
  function publish(url, mime, duration, quality, audio, source, mediaID, confirmed) {
    // The 64-URL cap bounds new URLs. A URL already published may still be
    // upgraded by later matching evidence even when the cap is full.
    if (routeExcluded.has(url) || (publishedURLs.size >= 64 && !publishedURLs.has(url))) { return; }
    if (confirmed) {
      // Matching episode evidence takes precedence over any prior episode-
      // mismatch suppression for this route.
      confirmedURLs.add(url);
      if (confirmedOut) { confirmedOut.add(url); }
      routeRejected.delete(url);
      if (routeConfirmed.size < 512) { routeConfirmed.add(url); }
      recordConfirmedOwner(url, owner);
    } else if (routeRejected.has(url)) {
      // Still rejected for this route: an ID-less response cannot restore it.
      return;
    }
    publishedURLs.add(url);
    if (typeof quality !== "string" || quality.length > 32) { quality = undefined; }
    report(url, mime, source, undefined, {
      __proto__: null, durationSec: duration, mediaMode: duration || source === "site.chapter" ? "vod" : undefined,
      audioURL: audio || undefined, quality: quality || undefined, mediaID: mediaID,
      confirmed: confirmed || undefined
    });
    recordCaptureCID(route, url, mediaID, confirmed);
  }
  function rejectTrack(track, candidates, depth, field, duration, trackIdentity, trackSuppressed, trackEvidenced) {
    if (rejectionRemaining <= 0 || visitedRejected.has(track)) { return; }
    for (var i = 0; i < candidates.length && rejectionRemaining > 0; i++) {
      rejectionRemaining--;
      recordRejected(candidates[i]);
    }
    walk(track, depth + 1, field, duration, trackIdentity, trackSuppressed, true, trackEvidenced);
    visitedRejected.add(track);
  }
  function extractTracks(obj, depth, duration, identity, suppressed, rejected, evidenced) {
    var videos = own(obj, "video") || own(obj, "dynamic_video_list");
    if (!Array.isArray(videos)) { return false; }

    var audios = own(obj, "audio") || own(obj, "dynamic_audio_list");
    var validAudios = [];
    if (Array.isArray(audios)) {
      for (var a = 0; a < Math.min(32, audios.length); a++) {
        var aTrack = own(audios, a);
        if (!aTrack || typeof aTrack !== "object") { continue; }
        var aSuppressed = suppressed || isAdObject(aTrack);
        var aLocal = objectMedia(aTrack);
        var aRejected = rejected || conflictingIdentity(identity, aLocal);
        var aIdentity = mergeIdentity(identity, aLocal);
        var aEvidenced = evidenced || matchesEpisode(aLocal);
        var aCandidates = trackURLs(aTrack);
        if (aRejected) {
          rejectTrack(aTrack, aCandidates, depth, "audio", duration, aIdentity, aSuppressed, aEvidenced);
          continue;
        }
        if (aSuppressed) {
          aCandidates.forEach(excludeSiteURL);
          continue;
        }
        if (aCandidates.length) {
          validAudios.push({ url: aCandidates[0], identity: aIdentity });
          aCandidates.forEach(excludeSiteURL);
        }
      }
    }
    for (var v = 0; v < Math.min(32, videos.length); v++) {
      var vTrack = own(videos, v);
      if (!vTrack || typeof vTrack !== "object") { continue; }
      var vSuppressed = suppressed || isAdObject(vTrack);
      var vLocal = objectMedia(vTrack);
      var vRejected = rejected || conflictingIdentity(identity, vLocal);
      var vIdentity = mergeIdentity(identity, vLocal);
      var vEvidenced = evidenced || matchesEpisode(vLocal);
      var vCandidates = trackURLs(vTrack);
      if (vRejected) {
        rejectTrack(vTrack, vCandidates, depth, "video", duration, vIdentity, vSuppressed, vEvidenced);
        continue;
      }
      if (vSuppressed) {
        vCandidates.forEach(excludeSiteURL);
        continue;
      }
      if (!vCandidates.length) { continue; }
      var audio = "";
      for (var ai = 0; ai < validAudios.length; ai++) {
        if (!conflictingIdentity(vIdentity, validAudios[ai].identity)) {
          audio = validAudios[ai].url;
          break;
        }
      }
      var vConfirmed = vEvidenced && confirmableCID(vIdentity);
      var vMediaID = displayMediaID(vIdentity);
      var height = seconds(own(vTrack, "height") || own(vTrack, "vheight"));
      publish(vCandidates[0], "video/mp4", duration, height ? height + "P" : own(vTrack, "definition"), audio, "site.dash", vMediaID, vConfirmed);
    }
    return true;
  }
  function walk(obj, depth, parent, inherited, identity, suppressed, rejected, evidenced) {
    if (!obj || typeof obj !== "object" || depth > 14) { return; }
    suppressed = suppressed || isAdObject(obj);
    var local = site.id === "xiaohongshu" ? { id: "" } : objectMedia(obj);
    rejected = rejected || conflictingIdentity(identity, local);
    if ((rejected ? rejectionRemaining : remaining) <= 0) { return; }
    identity = mergeIdentity(identity, local);
    evidenced = evidenced || matchesEpisode(local);
    // Require explicit matching IDs before applying the route's display fallbacks.
    var confirmed = !rejected && evidenced && confirmableCID(identity);
    // A shared object may be revisited once when inherited evidence strengthens
    // (accepted -> confirmed, ad-suppressed or rejected). Visiting under weaker
    // evidence never hides a stronger branch, and the work budget still bounds
    // total traversal.
    var seen = rejected ? visitedRejected : suppressed ? visitedSuppressed :
      confirmed ? visitedConfirmed : visitedAccepted;
    if (seen.has(obj)) { return; }
    seen.add(obj);
    var mediaID = displayMediaID(identity);
    function emit(raw, mime, duration, quality, audio, source, allCandidates) {
      if (suppressed || rejected) {
        var list = allCandidates && allCandidates.length ? allCandidates : [raw];
        for (var i = 0; i < list.length; i++) {
          var blocked = mediaURL(list[i], site.id === "ixigua");
          if (!blocked) { continue; }
          if (rejected) { recordRejected(blocked); } else { excludeSiteURL(blocked); }
        }
        return;
      }
      var url = mediaURL(raw, site.id === "ixigua");
      if (!url) { return; }
      if (site.id === "cctv" && (mime === "application/vnd.apple.mpegurl" || pathExtension(urlPath(url)) === "m3u8")) { hasManifest = true; }
      publish(url, mime, duration, quality, audio, source || "site.playurl", mediaID, confirmed);
    }
    var duration = playbackDuration(obj, inherited);
    var dash = (site.id === "bilibili" || site.id === "ixigua") &&
      extractTracks(obj, depth, duration, identity, suppressed, rejected, evidenced);
    if (site.id === "bilibili" && own(obj, "base_url")) { extractLiveLines(obj, duration, emit); }
    if (site.id === "tencent-video" && own(obj, "ul")) { extractTencentLines(obj, duration, emit); }
    var count = 0;
    for (var key in obj) {
      // A mismatched branch can retract its URLs without starving matching
      // siblings of traversal work, and hitting the 64-URL publish cap must not
      // prevent discovering and retracting later mismatched branches.
      if (++count > 128 || (rejected ? rejectionRemaining-- <= 0 : remaining-- <= 0)) { break; }
      if (/^(ad|ads|advertisement|adInfo|adList|preroll|tracking|cover|thumbnail|poster|avatar|image_list|music|audio|dynamic_audio_list|dynamic_video_list)$/i.test(key) ||
          (key === "video" && dash)) { continue; }
      var val = own(obj, key);
      if (val && typeof val === "object") {
        if (site.id === "cctv" && /^chapters\d*$/i.test(key) && Array.isArray(val)) {
          for (var c = 0; c < val.length && c < 64; c++) {
            var chapter = own(val, c), chapterURL = mediaURL(own(chapter, "url"), false);
            if (chapterURL) {
              if (rejected) { recordRejected(chapterURL); continue; }
              if (suppressed) { excludeSiteURL(chapterURL); continue; }
              if (chapters.length < 64) {
                var index = c + 1;
                chapters.push([chapterURL, "video/mp4", playbackDuration(chapter, 0), "#" + index,
                  "", "site.chapter", mediaID ? mediaID + ":chapter:" + index : "", confirmed]);
              }
            }
          }
        } else {
          walk(val, depth + 1, Array.isArray(obj) ? parent : key, duration, identity, suppressed, rejected, evidenced);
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
          try { walk(parseJSON(val), depth + 1, field, duration, identity, suppressed, rejected, evidenced); } catch (e) {}
        }
      }
    }
  }
  var programDuration = site.id === "cctv" ? playbackDuration(related, 0) : 0;
  walk(root, 0, "", programDuration, rootMedia, false, rootRejected, rootEvidenced);
  if (!hasManifest) { chapters.forEach(args => publish.apply(null, args)); }
  rejectedURLs.forEach(function (url) {
    if (!confirmedURLs.has(url)) {
      if (owner && retractPayloadConfirmation(url, owner, !!(priorConfirmed && priorConfirmed.has(url)))) { return; }
      excludeRejectedURL(url);
    }
  });
  if (owner && priorConfirmed && rootRejected) {
    priorConfirmed.forEach(function (url) {
      if (!confirmedURLs.has(url) && !rejectedURLs.has(url)) {
        retractPayloadConfirmation(url, owner, true);
      }
    });
  }
  return publishedURLs.size;
}

function rejectMismatchedNote(obj, route, id) {
  var previous = stateSeen.get(obj);
  var priorConfirmed = previous && previous.epoch === epoch ? previous.confirmedURLs : null;
  extractSite(obj, route, { id: id }, false, true, obj, priorConfirmed);
  if (previous && previous.epoch === epoch) { stateSeen.delete(obj); }
}

function scanSiteState(force) {
  if (!site || !site.globals) { return; }
  var route = routeMedia();
  var routeVerified = routeCIDVerified(route);
  for (var i = 0; i < site.globals.length; i++) {
    var contradicted = site.id === "xiaohongshu" ? privateList() : undefined;
    try {
      var root = own(pageWindow, site.globals[i]);
      var selected = contradicted ? selectCurrentNote(root, route.id, contradicted) : undefined;
      var obj = site.id === "xiaohongshu" ? (selected && selected.obj) : playbackObject(root);
      if (!obj || typeof obj !== "object") { continue; }
      // Track the playback payload so a reused state container can publish a
      // replacement without recycling the previous route's streams.
      var payload = contradicted ? obj : own(obj, "dash") || own(obj, "durl") || own(obj, "dynamic_video") || obj;
      if (typeof payload !== "object") { payload = obj; }
      var previous = stateSeen.get(payload);
      var priorConfirmed = previous && previous.epoch === epoch ? previous.confirmedURLs : null;
      var identity = objectMedia(obj);
      // The playback payload's own ID is episode evidence; the route ID that
      // replaces a missing one is display-only.
      var evidenced = identity.id !== "";
      if (site.id === "xiaohongshu") {
        // The note object is evidence only when it explicitly names this route's
        // note; the map key or a nested video.id is not.
        evidenced = !!(selected && selected.evidenced);
        identity.id = route.id;
        if (selected && selected.mismatched) {
          // The entry under the route's key names another note. Walk it as
          // rejected with the note's real ID, so its streams are retracted
          // (site.suppressed) instead of a provisional or previously confirmed
          // capture from the same entry staying in the collector.
          rejectMismatchedNote(obj, route, selected.id);
          continue;
        }
      }
      if (!compatibleMedia(route, identity)) {
        // Even retained state can identify URLs belonging to another episode.
        extractSite(obj, route, identity, evidenced, false, payload, priorConfirmed);
        if (previous && previous.epoch === epoch) { stateSeen.delete(payload); }
        continue;
      }
      if (previous) {
        // A payload already emitted this epoch is skipped unless its route CID
        // became verified since: the retained payload's captures were provisional
        // while the CID came from player state, and page/URL validation must now
        // reprocess it even when the numeric CID is unchanged.
        // A verified route CID that changes is equally authoritative: the page
        // may mutate the same payload in place (new URL, new player-state CID),
        // and the memoized emission must be rescanned or the replacement URL is
        // never published on an ordinary drain.
        var routeCIDChanged = routeVerified && (!previous.route ||
          previous.route.id !== route.id || previous.route.part !== route.part ||
          previous.route.cid !== route.cid);
        // Explicit episode evidence that appeared after the payload was first
        // memoized must rescan it: an ID-less note publishes provisionally, and
        // only a rescan can upgrade that capture to confirmed when note.noteId
        // finally names the route. Evidence that merely disappears does not
        // rescan, so a later confirmation is never downgraded.
        var evidenceUpgraded = evidenced && previous.evidenced !== true;
        if (previous.epoch === epoch && previous.emitted && !force &&
            (previous.routeVerified || !routeVerified) && !routeCIDChanged && !evidenceUpgraded) { continue; }
        // History edits and cached back navigation can present the same object
        // for the same media. A retained object cannot establish a new identity,
        // so route it through the bounded rejection walk to reject/retract its
        // stale URLs on the new route -- unless its own explicit identity changed
        // to match the new route, which is fresh episode evidence.
        if (previous.epoch !== epoch && (!route.id || previous.route.id !== route.id ||
            previous.route.cid !== route.cid || previous.route.part !== route.part)) {
          var revalidated = evidenced && explicitRouteMatch(route, identity) &&
            previous.identity !== identityKey(identity);
          if (!revalidated) {
            if (previous.rejectedEpoch !== epoch || force) {
              previous.rejectedEpoch = epoch;
              extractSite(obj, route, identity, false, true);
            }
            continue;
          }
        }
      }
      // Record the CID only after stale-state validation succeeds, so retained
      // SSR state from an earlier part cannot poison the new part's CID.
      if (site.id === "bilibili" && identity.cid && identityMatchesRoute(route, identity)) {
        var stateKey = route.id + ":" + route.part;
        if (!stateRouteCIDs[stateKey]) {
          if (objectKeys(stateRouteCIDs).length >= 64) {
            // Keep the active route tracked after saturation: evict the oldest
            // player-state hint (FIFO) instead of refusing the insert.
            delete stateRouteCIDs[objectKeys(stateRouteCIDs)[0]];
          }
          stateRouteCIDs[stateKey] = identity.cid;
        }
      }
      // Only a payload that actually published on this route is bound to it: a
      // payload rejected on the wrong route must stay eligible on its real one.
      var payloadConfirmed = new Set();
      var published = extractSite(obj, route, identity, evidenced, false, payload, priorConfirmed, payloadConfirmed);
      if (published > 0) {
        var trackedConfirmed = priorConfirmed ? new Set(priorConfirmed) : new Set();
        payloadConfirmed.forEach(function (url) { trackedConfirmed.add(url); });
        stateSeen.set(payload, { epoch: epoch, route: route, identity: identityKey(identity), evidenced: evidenced, emitted: true, routeVerified: routeVerified, confirmedURLs: trackedConfirmed.size ? trackedConfirmed : null });
      } else if (evidenceUpgraded && previous && previous.epoch === epoch) {
        // Remember the upgrade even when nothing new was published (the URL
        // may already be confirmed or excluded), so the payload is not
        // rescanned on every later drain.
        previous.evidenced = true;
        if (payloadConfirmed.size) {
          if (!previous.confirmedURLs) { previous.confirmedURLs = new Set(); }
          payloadConfirmed.forEach(function (url) { previous.confirmedURLs.add(url); });
        }
      }
    } catch (e) {} finally {
      // Process a matching card first so its independent confirmation
      // survives when another retained card changes identity.
      if (contradicted) {
        for (var j = 0; j < contradicted.length; j++) {
          var note = contradicted[j];
          try { rejectMismatchedNote(note.obj, route, note.id); } catch (e) {}
        }
      }
    }
  }
}

function extractResponse(body, raw) {
  var route = routeMedia();
  if (site.id === "xiaohongshu") {
    // The route ID only selected the note; the note object itself must name
    // the matching ID before the response counts as episode evidence. An entry
    // that explicitly names another note is walked as rejected so its streams
    // are retracted instead of being published for this route.
    var selected = selectCurrentNote(body, route.id);
    if (selected && selected.mismatched) {
      extractSite(selected.obj, route, { id: selected.id }, false, true);
      return;
    }
    extractSite(selected && selected.obj, route, { id: route.id }, !!(selected && selected.evidenced));
    return;
  }
  var request = apiMedia(raw);
  extractSite(body, route, request, request.id !== "");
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
