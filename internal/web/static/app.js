// Live log for a run page, its "follow the log" and expand/collapse toggles, and the
// select-all box on the choice table.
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

  // settings remembered in cookies ("1"/"0")
  const cookie = (name) => {
    const c = document.cookie.split("; ").find((c) => c.startsWith(name + "="));
    return c ? c.slice(name.length + 1) : null;
  };
  const setCookie = (name, on) => {
    document.cookie = name + "=" + (on ? "1" : "0") + "; path=/; max-age=31536000; samesite=lax";
  };
  // Follow the log (on unless turned off): keep its newest line in view. Scrolling up
  // pauses that until you scroll back to the end.
  const followCookie = "arcane-update-follow";
  const follow = document.getElementById("follow");
  follow.checked = cookie(followCookie) !== "0";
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
    setCookie(followCookie, follow.checked);
    if (follow.checked) { pinned = true; toEnd(); }
  });

  // Expand: the log takes the whole run area (remembered). A page with a question or
  // the update list starts collapsed, so what needs an answer is never hidden.
  const expandCookie = "arcane-update-expand";
  const expand = document.getElementById("expand");
  const page = log.closest(".runpage");
  const needsYou = document.querySelector(".card.ask, form[action$='/apply']");
  const setExpanded = (on) => {
    const keep = follow.checked && pinned;
    page.classList.toggle("expanded", on);
    expand.textContent = on ? "Collapse" : "Expand";
    expand.setAttribute("aria-pressed", on ? "true" : "false");
    expand.title = on ? "Show the run's details again (Esc)" : "Show only the log (Esc to go back)";
    if (keep) toEnd();
  };
  expand.hidden = false;
  setExpanded(cookie(expandCookie) === "1" && !needsYou);
  expand.addEventListener("click", () => {
    const on = !page.classList.contains("expanded");
    setCookie(expandCookie, on);
    setExpanded(on);
  });
  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape" && page.classList.contains("expanded")) {
      setCookie(expandCookie, false);
      setExpanded(false);
    }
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
