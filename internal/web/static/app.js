// Live log for a run page, and the select-all box on the choice table.
"use strict";
(function () {
  const all = document.getElementById("all");
  if (all) {
    all.addEventListener("change", () => {
      document.querySelectorAll('input[name="c"]').forEach((b) => { b.checked = all.checked; });
    });
  }

  const log = document.getElementById("log");
  if (!log || !log.dataset.events) return;
  const icons = { ok: "✔", skip: "⏭", warn: "!", fail: "✗" };
  markSteps();
  window.scrollTo(0, document.body.scrollHeight);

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
    const atEnd = window.innerHeight + window.scrollY >= document.body.scrollHeight - 40;
    log.append(li);
    markSteps();
    if (atEnd) window.scrollTo(0, document.body.scrollHeight);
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
