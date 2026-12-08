// Orchestrator UI behaviour. Every page works without this script; it adds:
//  - confirmation prompts for forms with data-confirm
//  - one-click actions (forms with data-async) that report in a toast
//  - live refresh of [data-live-id] regions when <body data-live="N">
//  - a screen preview that reloads while the page is open ([data-preview])
(function () {
  "use strict";

  // "Start updating 12 rooms to 0.9.0? ...", from the form's choices.
  function rolloutQuestion(f) {
    var rel = f.querySelector("[name=release_id]"), grp = f.querySelector("[name=group]");
    var ver = rel && rel.selectedOptions[0] ? rel.selectedOptions[0].textContent : "this update";
    var opt = grp && grp.selectedOptions[0];
    var n = opt ? parseInt(opt.getAttribute("data-rooms") || "0", 10) : 0;
    var rooms = n === 1 ? "1 room" : n + " rooms";
    if (opt && opt.value) rooms += " in " + opt.value;
    var plan = f.querySelector("[name=plan]:checked");
    var how = plan && plan.value === "all" ? " all at once" : ", a few first";
    return "Start updating " + rooms + " to " + ver + how + "? Screens restart during the update.";
  }

  var toastTimer;
  function toast(msg, kind) {
    var t = document.getElementById("rn-toast");
    if (!t) return;
    t.textContent = msg;
    t.className = "rn-msg rn-toast " + (kind || "info");
    t.hidden = false;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(function () { t.hidden = true; }, 7000);
  }

  document.addEventListener("submit", function (ev) {
    var f = ev.target;
    if (!(f instanceof HTMLFormElement)) return;
    var q = f.getAttribute("data-confirm");
    if (f.hasAttribute("data-confirm-rollout")) q = rolloutQuestion(f);
    if (q && !window.confirm(q)) {
      ev.preventDefault();
      return;
    }
    if (!f.hasAttribute("data-async")) return;
    ev.preventDefault();
    var btn = f.querySelector("button[type=submit],button:not([type])");
    if (btn) { btn.disabled = true; btn.classList.add("rn-busy"); }
    toast("Sending…", "info");
    fetch(f.action, {
      method: "POST",
      credentials: "same-origin",
      headers: { "Accept": "application/json", "Content-Type": "application/x-www-form-urlencoded" },
      body: new URLSearchParams(new FormData(f)).toString()
    }).then(function (r) {
      return r.json().catch(function () { return { ok: false, error: "Unexpected reply (" + r.status + ")." }; });
    }).then(function (j) {
      toast(j.message || j.error || (j.ok ? "Done." : "That didn't work."), j.ok ? "ok" : (j.pending ? "warn" : "bad"));
      refresh();
    }).catch(function () {
      toast("Couldn't reach the orchestrator.", "bad");
    }).finally(function () {
      if (btn) { btn.disabled = false; btn.classList.remove("rn-busy"); }
    });
  });

  // Live regions: re-fetch this page and swap in the marked parts.
  var busy = false;
  function refresh() {
    if (busy || document.hidden) return;
    busy = true;
    fetch(location.href, { credentials: "same-origin", headers: { "Accept": "text/html" } })
      .then(function (r) {
        if (!r.ok || r.url.indexOf("/ui/login") >= 0) throw new Error("stop");
        return r.text();
      })
      .then(function (html) {
        var doc = new DOMParser().parseFromString(html, "text/html");
        document.querySelectorAll("[data-live-id]").forEach(function (el) {
          var id = el.getAttribute("data-live-id");
          var next = doc.querySelector('[data-live-id="' + id + '"]');
          if (next && next.innerHTML !== el.innerHTML) el.replaceWith(document.importNode(next, true));
        });
        var side = document.querySelector(".rn-nav"), nside = doc.querySelector(".rn-nav");
        if (side && nside && side.innerHTML !== nside.innerHTML) side.replaceWith(document.importNode(nside, true));
      })
      .catch(function () {})
      .finally(function () { busy = false; });
  }
  var live = parseInt(document.body.getAttribute("data-live") || "0", 10);
  if (live > 0) setInterval(refresh, live * 1000);

  // Fleet-settings pages: a setting's control is disabled until its
  // "Set for ..." box is ticked (unticked values aren't saved anyway).
  document.querySelectorAll("[data-sethere]").forEach(function (row) {
    var box = row.querySelector(".rn-sethere input");
    var val = row.querySelector(".rn-layer-value");
    if (!box || !val) return;
    function sync() { val.disabled = !box.checked; }
    box.addEventListener("change", function () {
      sync();
      if (box.checked) {
        var first = val.querySelector("input:not([type=hidden]),select,textarea");
        if (first) first.focus();
      }
    });
    sync();
  });

  // Screen preview: reload the image every few seconds while visible.
  document.querySelectorAll("[data-preview]").forEach(function (box) {
    var url = box.getAttribute("data-preview");
    var img = box.querySelector("img");
    var empty = box.querySelector(".rn-preview-empty");
    function load() {
      if (document.hidden) return;
      var probe = new Image();
      probe.onload = function () {
        img.src = probe.src;
        img.hidden = false;
        if (empty) empty.hidden = true;
      };
      probe.src = url + "?t=" + Date.now();
    }
    setInterval(load, 4000);
  });
})();
