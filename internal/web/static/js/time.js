// Relative times ("5 min ago", "in 3 d") stay current while a page is
// open, in exactly the words the server rendered them with; hovering one
// shows the exact time in the reader's own time zone.
const MINUTE = 60e3, HOUR = 60 * MINUTE, DAY = 24 * HOUR;
const exact = new Intl.DateTimeFormat(undefined, {
  year: "numeric", month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", timeZoneName: "short",
});

function relative(date) {
  const d = Date.now() - date.getTime();
  const span = Math.abs(d);
  let amount;
  if (span < MINUTE) return "just now";
  if (span < HOUR) amount = `${Math.floor(span / MINUTE)} min`;
  else if (span < DAY) amount = `${Math.floor(span / HOUR)} h`;
  else if (span < 30 * DAY) amount = `${Math.floor(span / DAY)} d`;
  else return date.toISOString().slice(0, 10);
  return d < 0 ? `in ${amount}` : `${amount} ago`;
}

function refresh() {
  for (const node of document.querySelectorAll("time[data-relative]")) {
    const date = new Date(node.getAttribute("datetime"));
    if (Number.isNaN(date.getTime())) continue;
    node.textContent = relative(date);
    node.title = exact.format(date);
  }
}

// Elapsed times of what is still running advance every second. The
// server's whole seconds are the base, counted from when that part of the
// page arrived on this page's own clock, so a skewed system clock does not
// matter. A live refresh replaces every region at once, so the run's timer
// and its steps' arrive together, and each tick lands just after a whole
// second of that arrival, so they turn over together without skipping.
const arrived = new WeakMap();
let epoch = 0;
let ticking = null;

function duration(seconds) {
  if (seconds < 1) return "<1s";
  if (seconds < 60) return `${seconds}s`;
  const pad = (n) => String(n).padStart(2, "0");
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m ${pad(seconds % 60)}s`;
  return `${Math.floor(seconds / 3600)}h ${pad(Math.floor(seconds / 60) % 60)}m`;
}

function tick() {
  clearTimeout(ticking);
  ticking = null;
  const now = performance.now();
  const nodes = document.querySelectorAll("[data-elapsed]");
  for (const node of nodes) {
    if (!arrived.has(node)) {
      arrived.set(node, now);
      epoch = now;
    }
    node.textContent = duration(Number(node.dataset.elapsed) + Math.floor((now - arrived.get(node)) / 1000));
  }
  if (nodes.length && !document.hidden) {
    ticking = setTimeout(tick, 1000 - ((performance.now() - epoch) % 1000) + 20);
  }
}

function update() {
  refresh();
  tick();
}

update();
setInterval(refresh, 30e3);
document.addEventListener("visibilitychange", () => { if (!document.hidden) update(); });
document.addEventListener("gitman:refreshed", update);
