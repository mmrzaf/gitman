// Fuzzy matching for pickers: every character of the query must appear
// in the text, in order, not necessarily together — "chgo" finds
// "internal/pay/charge.go".

// match returns { score, at } — lower scores are better matches, and at
// lists the matched characters' positions — or null when text does not
// match. A match that starts earlier, is tighter, or starts a word or a
// path segment scores better, so "app" puts "app.py" before
// "a-longer-path/app.py".
export function match(query, text) {
  const q = query.toLowerCase();
  if (q === "") return { score: text.length, at: [] };
  const t = text.toLowerCase();
  // Prefer a match whose last path segment holds the query, then any.
  const start = Math.max(t.lastIndexOf("/") + 1, 0);
  return scan(q, t, start) ?? (start > 0 ? scan(q, t, 0) : null);
}

function scan(q, t, from) {
  const at = together(q, t, from) ?? spread(q, t, from);
  if (!at) return null;
  const span = at[at.length - 1] - at[0];
  const boundary = startsWord(t, at[0]) ? 0 : 5;
  const outside = from === 0 && t.includes("/") ? 20 : 0;
  return { score: span + at[0] * 0.1 + boundary + outside + t.length * 0.01, at };
}

// together finds the query as it was typed, at the start of a word when it
// can.
function together(q, t, from) {
  let first = -1;
  for (let i = t.indexOf(q, from); i >= 0; i = t.indexOf(q, i + 1)) {
    if (startsWord(t, i)) { first = i; break; }
    if (first < 0) first = i;
  }
  return first < 0 ? null : Array.from(q, (_, i) => first + i);
}

// spread finds the query's characters in order, then takes them again from
// the last one backwards, which draws them as close together as they go.
function spread(q, t, from) {
  let i = from;
  for (const c of q) {
    i = t.indexOf(c, i) + 1;
    if (i === 0) return null;
  }
  const at = [];
  for (let qi = q.length - 1, ti = i - 1; qi >= 0; qi--, ti--) {
    ti = t.lastIndexOf(q[qi], ti);
    at.unshift(ti);
  }
  return at;
}

function startsWord(t, i) {
  return i === 0 || "/-_. ".includes(t[i - 1]);
}

// highlight is text as nodes, with the characters at the given positions
// in <mark>, so the reader sees why it matched.
export function highlight(text, at) {
  const nodes = [];
  const marked = new Set(at);
  let run = "";
  let inMark = false;
  const flush = () => {
    if (!run) return;
    if (inMark) {
      const mark = document.createElement("mark");
      mark.textContent = run;
      nodes.push(mark);
    } else {
      nodes.push(document.createTextNode(run));
    }
    run = "";
  };
  for (let i = 0; i < text.length; i++) {
    const m = marked.has(i);
    if (m !== inMark) {
      flush();
      inMark = m;
    }
    run += text[i];
  }
  flush();
  return nodes;
}
