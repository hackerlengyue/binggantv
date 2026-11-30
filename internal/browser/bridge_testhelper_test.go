package browser

const round69BridgeHarnessJS = `
function bridgePropertyName(page) {
  return Object.getOwnPropertyNames(page).find(name => /^kb-bridge-[a-f0-9]{32}$/.test(name));
}
function bridgeCall(page, secret, op, a, b, c, d) {
  const fn = page[bridgePropertyName(page)];
  return typeof fn === "function" ? fn(secret, op, a, b, c, d) : "[]";
}
function drainPage(page, secret, manual, ackID, resetID) {
  return bridgeCall(page, secret, "drain", manual === true, true, ackID || "", resetID || "");
}
function pendingDrain(page, secret) {
  return bridgeCall(page, secret, "pending");
}
function scanNow(page, secret) {
  return bridgeCall(page, secret, "scan", true);
}
function captureQueue(page, secret) {
  return JSON.parse(bridgeCall(page, secret, "queue") || "[]");
}
function batchIDOf(raw) {
  const parsed = JSON.parse(raw || "[]");
  const last = parsed.length ? parsed[parsed.length - 1] : null;
  return last && last.__kankanBatch ? last.__kankanBatch : "";
}
function parseDrainPage(raw) {
  const parsed = JSON.parse(raw || "[]");
  for (let i = 0; i < parsed.length; i++) {
    if (parsed[i] && parsed[i].__kankanPage) { return parsed[i]; }
  }
  return {};
}
function cachedBatchID(raw) {
  const parsed = JSON.parse(raw || "[]");
  const last = parsed.length ? parsed[parsed.length - 1] : null;
  return last && last.__kankanBatch ? last.__kankanBatch : "";
}
function hasUnauthenticatedBridge(page) {
  const names = ["__kankanShouldEmit", "__kankanMarkEmitted", "__kankanKeepDrain",
    "__kankanPendingDrain", "__kankanAckDrain", "__kankanResetEmitted", "__kankanDrainPage",
    "__kankanScanNow", "__kankanIsOwn", "__kankanSniffed"];
  for (const name of names) {
    if (name in page) { return name; }
  }
  return "";
}
`
