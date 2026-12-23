// Live pages. A page that can change while it is open names an event
// stream on <main data-live-events>. When something on it changes, the
// page fetches its own address again and swaps in the regions marked
// data-live-region, so the server-rendered page stays the only
// description of what is going on. A Run page also gets its shown step's
// output as "log" events, handed to log.js as "gitman:log" events.
//
// Keyboard focus survives a swap: the focused element's counterpart in
// the new region is focused again. What changed is announced to screen
// readers, and [data-live-status] shows whether the page is connected.
import { announce, focusable } from "./dom.js";

const main = document.querySelector("main[data-live-events]");
const statuses = [...document.querySelectorAll("[data-live-status]")];
const labels = { connecting: "Connecting…", open: "Live", retrying: "Reconnecting…" };

function setStatus(state) {
  for (const node of statuses) {
    node.dataset.state = state;
    node.hidden = state === "done";
    const label = node.querySelector("[data-live-label]");
    if (label && labels[state]) label.textContent = labels[state];
  }
}

// focusKey finds an element's counterpart in a freshly rendered region:
// by id, by link address, by its form's action, or else by its place
// among the region's focusable elements.
function focusKey(region, node) {
  if (node.id) return (fresh) => fresh.querySelector(`#${CSS.escape(node.id)}`);
  if (node.matches("a[href]")) return (fresh) => fresh.querySelector(`a[href="${CSS.escape(node.getAttribute("href"))}"]`);
  const form = node.closest("form[action]");
  if (form) return (fresh) => fresh.querySelector(`form[action="${CSS.escape(form.getAttribute("action"))}"] button`);
  const i = focusable(region).indexOf(node);
  return (fresh) => focusable(fresh)[i] || null;
}

// scrollState records the panels marked data-live-scroll. A live swap
// replaces their content, so without this a person reading further down
// a feed is sent back to the top by an unrelated push.
function scrollState(region) {
  const nodes = region.matches("[data-live-scroll]") ? [region] : [];
  nodes.push(...region.querySelectorAll("[data-live-scroll]"));
  return nodes.map((node) => [node.dataset.liveScroll, node.scrollTop, node.scrollLeft]);
}

function restoreScroll(region, state) {
  for (const [key, top, left] of state) {
    const node = region.matches(`[data-live-scroll="${CSS.escape(key)}"]`)
      ? region
      : region.querySelector(`[data-live-scroll="${CSS.escape(key)}"]`);
    if (!node) continue;
    node.scrollTop = top;
    node.scrollLeft = left;
  }
}

// inUse is what a person is in the middle of: a question being confirmed, an
// open menu, an open dialog. Replacing the region under it would take the
// form away from the button about to be pressed, which then does nothing.
const inUse = "form[data-confirming], [data-menu][open], dialog[open]";

function announcements(root) {
  return [...root.querySelectorAll("[data-announce]")].map((node) => node.dataset.announce);
}

if (!main || !("EventSource" in window)) {
  setStatus("done");
} else {
  const log = document.querySelector("[data-log]");
  const url = new URL(main.dataset.liveEvents, location.href);
  if (log) {
    url.searchParams.set("step", log.dataset.logStep);
    url.searchParams.set("after", log.dataset.logAfter);
  }
  let source = null;
  let pending = null;
  let latest = 0;
  let refreshing = false;
  let dirty = false;
  let lastRefresh = 0;
  // Whether a region was left as it was because it was in use.
  let heldBack = false;
  let retryDelay = 3000;

  const scheduleRefresh = () => {
    if (refreshing) { dirty = true; return; }
    if (pending) return;
    pending = setTimeout(() => { pending = null; refresh(); }, Math.max(300, 1000 - (Date.now() - lastRefresh)));
  };

  // An EventSource retries by itself after a dropped connection, but an
  // answer that is not a stream — a proxy's 502 during a restart, an
  // error page, a redirect to sign in — ends it for good. Then a new one
  // is opened, backing off, resuming the log after the last line shown,
  // and the page is refreshed for whatever changed in between.
  const connect = () => {
    setStatus("connecting");
    source = new EventSource(url);
    source.addEventListener("open", () => {
      retryDelay = 3000;
      setStatus("open");
      // Close the gap between the page being rendered and this stream
      // subscribing: a step can change in that window, and its notice
      // would otherwise be missed until the next change.
      scheduleRefresh();
    });
    source.addEventListener("change", scheduleRefresh);
    source.addEventListener("log", (event) => {
      if (event.lastEventId) url.searchParams.set("after", event.lastEventId);
      document.dispatchEvent(new CustomEvent("gitman:log", { detail: JSON.parse(event.data) }));
    });
    source.addEventListener("error", () => {
      setStatus("retrying");
      if (source.readyState !== EventSource.CLOSED) return;
      setTimeout(() => { connect(); scheduleRefresh(); }, retryDelay);
      retryDelay = Math.min(retryDelay * 2, 60000);
    });
  };
  connect();

  // What was held back is brought up to date once the person is done.
  for (const type of ["close", "toggle"]) {
    document.addEventListener(type, () => { if (heldBack) scheduleRefresh(); }, true);
  }

  async function refresh() {
    // Only the newest refresh may change the page: an older one that
    // answers late must not put back what a newer one already replaced.
    if (refreshing) { dirty = true; return; }
    refreshing = true;
    dirty = false;
    lastRefresh = Date.now();
    const controller = new AbortController();
    const timeout = setTimeout(() => controller.abort(), 10000);
    try {
    const mine = ++latest;
    const address = location.href;
    let response, text;
    try {
      response = await fetch(address, { headers: { Accept: "text/html", "X-Gitman-Refresh": "regions" }, signal: controller.signal });
      text = await response.text();
    } catch {
      return;
    }
    if (mine !== latest || !response.ok) return;
    // The view changed meanwhile, as when a list was filtered: this answer
    // is about the one that is gone.
    if (address !== location.href) {
      dirty = true;
      return;
    }
    // Sent to sign in: this page's session has ended, so show that.
    if (response.redirected) {
      location.reload();
      return;
    }
    const fresh = new DOMParser().parseFromString(text, "text/html");

    // Following the run rather than a step picked by hand: when the run
    // starts its first step, or moves on to the next, show that step's
    // output instead.
    const freshStep = fresh.querySelector("[data-selected-step]")?.dataset.selectedStep;
    const picked = new URL(location.href).searchParams.has("step");
    if (freshStep && !picked && (!log || freshStep !== log.dataset.logStep)) {
      location.reload();
      return;
    }
    const before = announcements(document);
    heldBack = false;
    for (const region of document.querySelectorAll("[data-live-region]")) {
      const replacement = fresh.querySelector(`[data-live-region="${region.dataset.liveRegion}"]`);
      if (!replacement) continue;
      if (region.querySelector(inUse)) {
        heldBack = true;
        continue;
      }
      const focused = region.contains(document.activeElement) ? focusKey(region, document.activeElement) : null;
      const scrolled = scrollState(region);
      const imported = document.importNode(replacement, true);
      region.replaceWith(imported);
      if (focused) focused(imported)?.focus({ preventScroll: true });
      restoreScroll(imported, scrolled);
    }
    document.dispatchEvent(new CustomEvent("gitman:refreshed"));
    const changed = announcements(document).filter((words) => !before.includes(words));
    if (changed.length) announce(changed.join(". "));
    // A finished run has nothing left to update.
    if (!heldBack && !fresh.querySelector("main[data-live-events]")) {
      source.close();
      setStatus("done");
    }
    } finally {
      clearTimeout(timeout);
      refreshing = false;
      if (dirty) scheduleRefresh();
    }
  }
}
