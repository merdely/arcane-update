// Live log for a run page, its "follow the log" toggle, and the select-all box on the
// choice table.
"use strict";
(function () {
  const all = document.getElementById("all");
  if (all) {
    all.addEventListener("change", () => {
      document.querySelectorAll('input[name="c"]').forEach((b) => { b.checked = all.checked; });
    });
  }

  const log = document.getElementById("log");
  if (!log) return;
  const icons = { ok: "✔", skip: "⏭", warn: "!", fail: "✗" };

  // Follow the log (on unless turned off; remembered in a cookie): keep its newest
  // line in view. Scrolling up pauses that until you scroll back to the end.
  const followCookie = "arcane-update-follow";
  const follow = document.getElementById("follow");
  follow.checked = !document.cookie.split("; ").includes(followCookie + "=0");
  follow.parentElement.hidden = false;
  let pinned = true;
  // The log scrolls inside its box when the page fits the window (see style.css);
  // on short screens the whole page scrolls instead.
  const boxed = () => getComputedStyle(log).overflowY === "auto";
  const atEnd = () => boxed()
    ? log.scrollTop + log.clientHeight >= log.scrollHeight - 30
    : window.innerHeight + window.scrollY >= document.body.scrollHeight - 30;
  const toEnd = () => {
    if (boxed()) log.scrollTop = log.scrollHeight;
    else window.scrollTo(0, document.body.scrollHeight);
  };
  log.addEventListener("scroll", () => { pinned = atEnd(); });
  window.addEventListener("scroll", () => { if (!boxed()) pinned = atEnd(); });
  follow.addEventListener("change", () => {
    document.cookie = followCookie + "=" + (follow.checked ? "1" : "0") + "; path=/; max-age=31536000; samesite=lax";
    if (follow.checked) { pinned = true; toEnd(); }
  });

  markSteps();
  if (follow.checked) toEnd();
  if (!log.dataset.events) return;

  const es = new EventSource(log.dataset.events + "?after=" + (log.dataset.last || 0));
  es.onmessage = (m) => {
    const e = JSON.parse(m.data);
    if (e.kind === "phase" || e.kind === "ask") {
      es.close();
      location.reload();
      return;
    }
    const li = document.createElement("li");
    li.className = e.kind;
    li.dataset.seq = e.seq;
    if (e.ref) li.dataset.ref = e.ref;
    const t = document.createElement("time");
    t.textContent = new Date(e.time).toLocaleTimeString([], { hour12: false });
    li.append(t, " " + (e.result ? icons[e.result.status] + " [" + e.result.agent + "] " : "") + e.text);
    const keep = follow.checked && pinned;
    log.append(li);
    markSteps();
    if (keep) toEnd();
  };
  es.addEventListener("end", () => { es.close(); location.reload(); });

  // a finished step replaces its "running" line
  function markSteps() {
    log.querySelectorAll("li[data-ref]").forEach((d) => {
      const s = log.querySelector('li.step[data-seq="' + d.dataset.ref + '"]');
      if (s) s.remove();
    });
  }
})();
